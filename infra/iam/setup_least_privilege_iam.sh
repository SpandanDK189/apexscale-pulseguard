#!/usr/bin/env bash
# Idempotent least-privilege IAM & Workload Identity setup for PulseGuard (SP-08).
# Usage: ./infra/iam/setup_least_privilege_iam.sh <PROJECT_ID> [DATASET_ID]
set -euo pipefail

PROJECT_ID="${1:-pulseguard-apexscale}"
DATASET_ID="${2:-pulseguard_telemetry}"
ROLE_ID="pulseguardCloudRunScaler"

INTERCEPTOR_SA="pulseguard-interceptor-sa@${PROJECT_ID}.iam.gserviceaccount.com"
AGENT_SA="pulseguard-agent-sa@${PROJECT_ID}.iam.gserviceaccount.com"

echo "[1/5] Enabling Secret Manager & Cloud Logging APIs..."
gcloud services enable secretmanager.googleapis.com logging.googleapis.com run.googleapis.com bigquery.googleapis.com monitoring.googleapis.com \
  --project "${PROJECT_ID}"

echo "[2/5] Creating dedicated service accounts (idempotent)..."
gcloud iam service-accounts describe "${INTERCEPTOR_SA}" --project "${PROJECT_ID}" >/dev/null 2>&1 || \
  gcloud iam service-accounts create pulseguard-interceptor-sa \
    --display-name="PulseGuard Telemetry Interceptor" \
    --project "${PROJECT_ID}"

gcloud iam service-accounts describe "${AGENT_SA}" --project "${PROJECT_ID}" >/dev/null 2>&1 || \
  gcloud iam service-accounts create pulseguard-agent-sa \
    --display-name="PulseGuard Autonomous Agent" \
    --project "${PROJECT_ID}"

echo "[3/5] Creating/updating minimal custom role ${ROLE_ID}..."
if gcloud iam roles describe "${ROLE_ID}" --project "${PROJECT_ID}" >/dev/null 2>&1; then
  gcloud iam roles update "${ROLE_ID}" \
    --project "${PROJECT_ID}" \
    --permissions="run.services.get,run.services.update" \
    --stage="GA"
else
  gcloud iam roles create "${ROLE_ID}" \
    --project "${PROJECT_ID}" \
    --title="PulseGuard Cloud Run Scaler" \
    --description="Minimal role allowing PulseGuard to read and patch Cloud Run minInstanceCount." \
    --permissions="run.services.get,run.services.update" \
    --stage="GA"
fi

echo "[4/5] Binding least-privilege roles to ${INTERCEPTOR_SA}..."
for role in roles/bigquery.dataEditor roles/monitoring.viewer roles/logging.logWriter; do
  gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
    --member="serviceAccount:${INTERCEPTOR_SA}" \
    --role="${role}" >/dev/null
done

echo "[5/5] Binding least-privilege roles to ${AGENT_SA}..."
for role in "projects/${PROJECT_ID}/roles/${ROLE_ID}" roles/secretmanager.secretAccessor roles/logging.logWriter roles/aiplatform.user; do
  gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
    --member="serviceAccount:${AGENT_SA}" \
    --role="${role}" >/dev/null
done

echo "Done! Attach these service accounts to Cloud Run services via --service-account (zero static keys)."
echo "  telemetry-interceptor -> ${INTERCEPTOR_SA}"
echo "  agent-core            -> ${AGENT_SA}"
