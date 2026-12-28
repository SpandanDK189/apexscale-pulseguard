// PulseGuard Real Traffic Trace Replay CLI (Go).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/SpandanDK189/pulseguard/load-simulator/replay"
)

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(val string) error {
	for _, part := range strings.Split(val, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			*m = append(*m, trimmed)
		}
	}
	return nil
}

func splitPatterns(raw string, fallback []string) []string {
	if strings.TrimSpace(raw) == "" {
		return fallback
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	if len(out) == 0 {
		return fallback
	}
	return out
}

func main() {
	var traceFlags multiFlag
	flag.Var(&traceFlags, "trace", "Trace file (.csv, .jsonl, .ndjson) or directory (repeatable or comma-separated)")
	formatFlag := flag.String("format", "", "Override file format: csv | jsonl | ndjson")
	baselineWindow := flag.Int("baseline-window", 0, "Baseline seconds (0 = auto)")
	rollingWindow := flag.Int("rolling-window", 3, "Rolling average window in seconds")
	upstreamMult := flag.Float64("upstream-multiplier", 2.5, "Upstream onset multiplier vs baseline")
	checkoutMult := flag.Float64("checkout-multiplier", 2.5, "Checkout onset multiplier vs baseline")
	minDeltaRPS := flag.Float64("min-delta-rps", 10.0, "Minimum RPS rise above baseline")
	capacityRPS := flag.Float64("capacity-rps", -1.0, "Explicit checkout saturation capacity RPS (negative = auto)")
	cloudRunColdStart := flag.Float64("cloud-run-cold-start", 30.0, "Cloud Run cold-start threshold (s)")
	gkeColdStart := flag.Float64("gke-cold-start", 60.0, "GKE cold-start threshold (s)")
	upstreamPatterns := flag.String("upstream-patterns", "", "Comma-separated upstream path substrings")
	checkoutPatterns := flag.String("checkout-patterns", "", "Comma-separated checkout path substrings")
	doReplay := flag.Bool("replay", false, "Replay trace(s) live against -url")
	targetURL := flag.String("url", "http://127.0.0.1:8000", "Target store service URL for -replay")
	speed := flag.Float64("speed", 1.0, "Replay speed multiplier (e.g. 2.0 = 2x faster)")
	preservePaths := flag.Bool("preserve-paths", false, "Send original endpoint paths on replay")
	concurrency := flag.Int("concurrency-limit", 300, "Max concurrent in-flight HTTP requests")
	outputJSON := flag.String("output-json", "", "Optional file path to write JSON report")
	flag.Parse()

	targets := append([]string(nil), traceFlags...)
	targets = append(targets, flag.Args()...)
	if len(targets) == 0 {
		fmt.Fprintln(os.Stderr, "ERROR: provide at least one trace via -trace <path>")
		os.Exit(1)
	}

	paths, err := replay.ExpandTracePaths(targets)
	if err != nil || len(paths) == 0 {
		fmt.Fprintf(os.Stderr, "ERROR: %v (no supported trace files found)\n", err)
		os.Exit(1)
	}

	cfg := replay.DefaultConfig()
	cfg.BaselineWindowSec = *baselineWindow
	cfg.RollingWindowSec = *rollingWindow
	cfg.UpstreamMultiplier = *upstreamMult
	cfg.CheckoutMultiplier = *checkoutMult
	cfg.MinDeltaRPS = *minDeltaRPS
	if *capacityRPS >= 0 {
		v := *capacityRPS
		cfg.CapacityRPS = &v
	}
	cfg.CloudRunColdStartSec = *cloudRunColdStart
	cfg.GKEColdStartSec = *gkeColdStart
	cfg.UpstreamPatterns = splitPatterns(*upstreamPatterns, replay.DefaultUpstreamPatterns)
	cfg.CheckoutPatterns = splitPatterns(*checkoutPatterns, replay.DefaultCheckoutPatterns)

	report, err := replay.AnalyzeTraces(paths, cfg, *formatFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "ERROR analyzing traces: %v\n", err)
		os.Exit(1)
	}

	if *doReplay {
		for i, p := range paths {
			events, err := replay.LoadTrace(p, *formatFlag, cfg.UpstreamPatterns, cfg.CheckoutPatterns)
			if err != nil {
				fmt.Fprintf(os.Stderr, "ERROR loading %s for replay: %v\n", p, err)
				os.Exit(1)
			}
			res, err := replay.ReplayTrace(context.Background(), events, replay.ReplayOptions{
				TargetURL:          *targetURL,
				Speed:              *speed,
				PreservePaths:      *preservePaths,
				ConcurrencyLimit:   *concurrency,
				RequestTimeout:     5 * time.Second,
				UpstreamWarningSec: report.Traces[i].UpstreamWarningSec,
				ProgressCb:         func(msg string) { fmt.Println(msg) },
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "ERROR replaying %s: %v\n", p, err)
				os.Exit(1)
			}
			res.Source = p
			report.Replay = append(report.Replay, res)
		}
	}

	replay.PrintReport(os.Stdout, report)

	if strings.TrimSpace(*outputJSON) != "" {
		outPath := strings.TrimSpace(*outputJSON)
		if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
			fmt.Fprintf(os.Stderr, "ERROR creating output dir: %v\n", err)
			os.Exit(1)
		}
		data, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERROR marshaling report: %v\n", err)
			os.Exit(1)
		}
		if err := os.WriteFile(outPath, append(data, '\n'), 0644); err != nil {
			fmt.Fprintf(os.Stderr, "ERROR writing %s: %v\n", outPath, err)
			os.Exit(1)
		}
		fmt.Printf("Saved JSON report to %s\n", outPath)
	}
}
