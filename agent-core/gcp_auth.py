"""Keyless-first GCP Workload Identity / Application Default Credentials provider.

Follows the standard GCP ADC resolution chain without hardcoded key paths:
1. ``google.auth.default`` (when installed and no custom test overrides are provided)
2. ``GOOGLE_APPLICATION_CREDENTIALS`` JSON (``authorized_user`` refresh token fallback)
3. GCP Workload Identity / Compute Metadata Server (``Metadata-Flavor: Google``)
4. Local ``gcloud auth application-default login`` credentials file
5. Graceful ``auth_mode = "none"`` (no exception at startup; callers stay in dry-run/failsafe)
"""

from __future__ import annotations

import json
import os
from pathlib import Path
import threading
import time
from typing import Optional, Sequence

import httpx

DEFAULT_METADATA_BASE_URL = "http://metadata.google.internal"
DEFAULT_TOKEN_ENDPOINT = "https://oauth2.googleapis.com/token"
DEFAULT_SCOPES = ("https://www.googleapis.com/auth/cloud-platform",)
METADATA_PROBE_TIMEOUT_SEC = 0.4
TOKEN_REFRESH_BUFFER_SEC = 120.0


def _resolve_default_adc_path() -> Optional[Path]:
    if os.name == "nt":
        app_data = os.environ.get("APPDATA")
        if app_data:
            return Path(app_data) / "gcloud" / "application_default_credentials.json"
    home = os.environ.get("HOME") or str(Path.home())
    if home:
        return Path(home) / ".config" / "gcloud" / "application_default_credentials.json"
    return None


class GCPAuthProvider:
    """Thread-safe GCP OAuth2 bearer token provider backed by Workload Identity / ADC."""

    def __init__(
        self,
        scopes: Sequence[str] = DEFAULT_SCOPES,
        project_id: Optional[str] = None,
        metadata_base_url: str = DEFAULT_METADATA_BASE_URL,
        token_endpoint: str = DEFAULT_TOKEN_ENDPOINT,
        explicit_credentials_file: Optional[str] = None,
        default_adc_path: Optional[str] = None,
        transport: Optional[httpx.BaseTransport] = None,
    ) -> None:
        self.scopes = tuple(scopes) if scopes else DEFAULT_SCOPES
        self.metadata_base_url = metadata_base_url.rstrip("/")
        self.token_endpoint = token_endpoint
        self._transport = transport
        self._lock = threading.Lock()

        self._project_id = (
            (project_id or "").strip()
            or os.environ.get("GCP_PROJECT_ID", "").strip()
            or os.environ.get("GOOGLE_CLOUD_PROJECT", "").strip()
        )
        self._auth_mode = "none"
        self._cached_token: Optional[str] = None
        self._token_expiry: float = 0.0
        self._google_creds = None
        self._adc_creds: Optional[dict] = None

        use_overrides = (
            metadata_base_url != DEFAULT_METADATA_BASE_URL
            or token_endpoint != DEFAULT_TOKEN_ENDPOINT
            or explicit_credentials_file is not None
            or default_adc_path is not None
            or transport is not None
        )

        # 1. Prefer official google-auth ADC when available and not overridden in unit tests.
        if not use_overrides and self._try_google_auth_default():
            return

        # 2. Explicit credentials file (GOOGLE_APPLICATION_CREDENTIALS or test override).
        env_creds_path = explicit_credentials_file or os.environ.get("GOOGLE_APPLICATION_CREDENTIALS", "").strip()
        if env_creds_path and self._try_load_authorized_user_file(Path(env_creds_path), "env_credentials"):
            return

        # 3. GCP Workload Identity / Compute Metadata Server.
        if self._probe_metadata_server():
            self._auth_mode = "workload_identity"
            return

        # 4. Local gcloud application-default credentials JSON file.
        adc_path = Path(default_adc_path) if default_adc_path else _resolve_default_adc_path()
        if adc_path and self._try_load_authorized_user_file(adc_path, "gcloud_adc"):
            return

    @property
    def auth_mode(self) -> str:
        return self._auth_mode

    @property
    def project_id(self) -> str:
        return self._project_id

    def _new_client(self, timeout_sec: float = 5.0) -> httpx.Client:
        return httpx.Client(timeout=timeout_sec, transport=self._transport)

    def _try_google_auth_default(self) -> bool:
        try:
            import google.auth  # type: ignore[import-untyped]
            from google.auth.transport.requests import Request  # type: ignore[import-untyped]
        except ImportError:
            return False

        try:
            creds, detected_project = google.auth.default(scopes=list(self.scopes))
            self._google_creds = (creds, Request)
            if not self._project_id and detected_project:
                self._project_id = str(detected_project).strip()
            self._auth_mode = "google_auth_adc"
            return True
        except Exception:
            return False

    def _try_load_authorized_user_file(self, path: Path, mode_label: str) -> bool:
        if not path.is_file():
            return False
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except Exception:
            return False

        if data.get("type") != "authorized_user":
            return False
        if not (data.get("client_id") and data.get("client_secret") and data.get("refresh_token")):
            return False

        self._adc_creds = data
        self._auth_mode = mode_label
        if not self._project_id:
            self._project_id = (
                str(data.get("quota_project_id") or data.get("project_id") or "").strip()
            )
        return True

    def _probe_metadata_server(self) -> bool:
        try:
            token, expires_in = self._fetch_metadata_token(timeout_sec=METADATA_PROBE_TIMEOUT_SEC)
        except Exception:
            return False

        if not token:
            return False

        with self._lock:
            self._cached_token = token
            self._token_expiry = time.time() + float(expires_in)

        if not self._project_id:
            try:
                proj = self._fetch_metadata_project_id(timeout_sec=METADATA_PROBE_TIMEOUT_SEC)
                if proj:
                    self._project_id = proj
            except Exception:
                pass
        return True

    def _fetch_metadata_token(self, timeout_sec: float = 1.5) -> tuple[str, int]:
        url = f"{self.metadata_base_url}/computeMetadata/v1/instance/service-accounts/default/token"
        with self._new_client(timeout_sec=timeout_sec) as client:
            resp = client.get(url, headers={"Metadata-Flavor": "Google"})
            resp.raise_for_status()
            payload = resp.json()
            token = str(payload.get("access_token") or "")
            expires_in = int(payload.get("expires_in") or 300)
            return token, expires_in

    def _fetch_metadata_project_id(self, timeout_sec: float = 1.0) -> str:
        url = f"{self.metadata_base_url}/computeMetadata/v1/project/project-id"
        with self._new_client(timeout_sec=timeout_sec) as client:
            resp = client.get(url, headers={"Metadata-Flavor": "Google"})
            resp.raise_for_status()
            return resp.text.strip()

    def _exchange_refresh_token(self, timeout_sec: float = 1.5) -> tuple[str, int]:
        assert self._adc_creds is not None
        token_uri = self.token_endpoint
        if token_uri == DEFAULT_TOKEN_ENDPOINT and self._adc_creds.get("token_uri"):
            token_uri = str(self._adc_creds["token_uri"])

        form = {
            "grant_type": "refresh_token",
            "client_id": str(self._adc_creds["client_id"]),
            "client_secret": str(self._adc_creds["client_secret"]),
            "refresh_token": str(self._adc_creds["refresh_token"]),
        }
        with self._new_client(timeout_sec=timeout_sec) as client:
            resp = client.post(token_uri, data=form)
            resp.raise_for_status()
            payload = resp.json()
            token = str(payload.get("access_token") or "")
            if not token:
                raise RuntimeError("Token endpoint response missing access_token")
            expires_in = int(payload.get("expires_in") or 3600)
            return token, expires_in

    def get_token(self, timeout_sec: float = 1.5) -> str:
        """Return a valid OAuth2 bearer token, refreshing when within 120s of expiry."""
        if self._auth_mode == "none":
            raise RuntimeError(
                "No GCP credentials available (configure Workload Identity, "
                "GOOGLE_APPLICATION_CREDENTIALS, or gcloud ADC)."
            )

        with self._lock:
            now = time.time()
            if self._cached_token and now < (self._token_expiry - TOKEN_REFRESH_BUFFER_SEC):
                return self._cached_token

            if self._auth_mode == "google_auth_adc" and self._google_creds is not None:
                creds, request_cls = self._google_creds
                creds.refresh(request_cls())
                token = str(creds.token or "")
                if not token:
                    raise RuntimeError("google-auth ADC returned empty token")
                expiry_ts = creds.expiry.timestamp() if getattr(creds, "expiry", None) else (now + 3600.0)
                self._cached_token = token
                self._token_expiry = float(expiry_ts)
                return token

            if self._auth_mode == "workload_identity":
                token, expires_in = self._fetch_metadata_token(timeout_sec=timeout_sec)
            elif self._adc_creds is not None:
                token, expires_in = self._exchange_refresh_token(timeout_sec=timeout_sec)
            else:
                raise RuntimeError("Unsupported GCP credential state")

            self._cached_token = token
            self._token_expiry = now + float(expires_in)
            return token
