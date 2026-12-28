// PulseGuard Flash-Sale Load Simulator (Go).
//
// Simulates realistic three-phase e-commerce traffic curves:
//  1. Baseline Phase (e.g. 5 RPS)
//  2. Sudden Flash-Sale Burst (e.g. 150-200 RPS)
//  3. Cooldown Phase (e.g. 10 RPS)
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	mrand "math/rand"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const sku = "PROD-FLASH-001"

var channels = []string{"amazon", "flipkart", "myntra", "ondc", "d2c"}

type bucketStats struct {
	s200, s503, s409, s400, other int
	lats                          []float64
}

func randomHex3() string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func targetForElapsed(elapsed float64, baseRPS, baseSec, spikeRPS, spikeSec int) (int, string) {
	if elapsed < float64(baseSec) {
		return baseRPS, "BASELINE"
	}
	if elapsed < float64(baseSec+spikeSec) {
		return spikeRPS, "FLASH_SALE_BURST 🔥"
	}
	cool := baseRPS * 2
	if cool < 5 {
		cool = 5
	}
	return cool, "COOLDOWN"
}

func main() {
	targetURL := flag.String("url", "http://127.0.0.1:8000", "Target API Gateway or Store Service URL")
	baselineRPS := flag.Int("baseline-rps", 5, "Baseline normal traffic RPS")
	spikeRPS := flag.Int("spike-rps", 150, "Flash-sale peak surge RPS")
	baselineSec := flag.Int("baseline-sec", 10, "Duration of baseline phase in seconds")
	spikeSec := flag.Int("spike-sec", 20, "Duration of spike surge phase in seconds")
	cooldownSec := flag.Int("cooldown-sec", 10, "Duration of cooldown phase in seconds")
	concurrency := flag.Int("concurrency", 300, "Maximum concurrent in-flight HTTP requests")
	flag.Parse()

	baseURL := strings.TrimRight(*targetURL, "/")
	totalDuration := *baselineSec + *spikeSec + *cooldownSec
	coolRPS := *baselineRPS * 2
	if coolRPS < 5 {
		coolRPS = 5
	}

	line := strings.Repeat("=", 90)
	fmt.Println(line)
	fmt.Println("🚀 PulseGuard Flash-Sale Traffic Simulator (Go)")
	fmt.Printf("Target URL:        %s\n", baseURL)
	fmt.Printf("Target SKU:        %s\n", sku)
	fmt.Printf("Baseline:          %d RPS for %ds\n", *baselineRPS, *baselineSec)
	fmt.Printf("Spike Burst:       %d RPS for %ds\n", *spikeRPS, *spikeSec)
	fmt.Printf("Cooldown:          %d RPS for %ds\n", coolRPS, *cooldownSec)
	fmt.Printf("Total Test Time:   %ds\n", totalDuration)
	fmt.Println(line)
	fmt.Printf("%-4s | %-22s | %-7s | %-8s | %-8s | %-8s | %-8s | %-10s\n",
		"SEC", "PHASE", "TARGET", "200 OK", "503 ERR", "409 LOCK", "OOS 400", "P95 LAT")
	fmt.Println(strings.Repeat("-", 90))

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        *concurrency,
			MaxIdleConnsPerHost: *concurrency,
			MaxConnsPerHost:     *concurrency + 100,
		},
	}

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		buckets = make(map[int]*bucketStats)
	)
	sem := make(chan struct{}, *concurrency)
	rng := mrand.New(mrand.NewSource(time.Now().UnixNano()))
	overallStart := time.Now()

	for sec := 0; sec < totalDuration; sec++ {
		secStart := time.Now()
		elapsed := secStart.Sub(overallStart).Seconds()
		rps, phaseName := targetForElapsed(elapsed, *baselineRPS, *baselineSec, *spikeRPS, *spikeSec)

		for i := 0; i < rps; i++ {
			ch := channels[rng.Intn(len(channels))]
			isCheckout := rng.Float64() < 0.85
			custID := "cust-" + randomHex3()

			wg.Add(1)
			go func(bucket int, channel string, checkout bool, customer string) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()

				reqStart := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()

				var req *http.Request
				var err error
				if checkout {
					payload, _ := json.Marshal(map[string]interface{}{
						"sku":         sku,
						"product_id":  sku,
						"quantity":    1,
						"channel":     channel,
						"customer_id": customer,
					})
					req, err = http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/checkout", bytes.NewReader(payload))
					if err == nil {
						req.Header.Set("Content-Type", "application/json")
					}
				} else {
					req, err = http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/products", nil)
				}

				statusCode := 599
				if err == nil {
					req.Header.Set("X-Client-Channel", channel)
					resp, doErr := client.Do(req)
					if doErr != nil {
						if errors.Is(doErr, context.DeadlineExceeded) {
							statusCode = 504
						}
					} else {
						statusCode = resp.StatusCode
						_, _ = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
				}

				latMs := float64(time.Since(reqStart).Microseconds()) / 1000.0
				mu.Lock()
				b, ok := buckets[bucket]
				if !ok {
					b = &bucketStats{}
					buckets[bucket] = b
				}
				b.lats = append(b.lats, latMs)
				switch statusCode {
				case 200:
					b.s200++
				case 503:
					b.s503++
				case 409:
					b.s409++
				case 400:
					b.s400++
				default:
					b.other++
				}
				mu.Unlock()
			}(sec, ch, isCheckout, custID)
		}

		if rem := time.Second - time.Since(secStart); rem > 0 {
			time.Sleep(rem)
		}

		reportSec := sec - 1
		if reportSec < 0 {
			reportSec = 0
		}
		mu.Lock()
		var s200, s503, s409, s400 int
		var p95 float64
		if b, ok := buckets[reportSec]; ok {
			s200, s503, s409, s400 = b.s200, b.s503, b.s409, b.s400
			if len(b.lats) > 0 {
				cp := append([]float64(nil), b.lats...)
				sort.Float64s(cp)
				idx := int(math.Floor(float64(len(cp)) * 0.95))
				if idx >= len(cp) {
					idx = len(cp) - 1
				}
				p95 = math.Round(cp[idx]*10) / 10
			}
		}
		mu.Unlock()

		fmt.Printf("%-4d | %-22s | %-7d | %-8d | %-8d | %-8d | %-8d | %.1f ms\n",
			sec, phaseName, rps, s200, s503, s409, s400, p95)
	}

	wg.Wait()

	var total200, total503, total409, total400, totalAll int
	var sumLat float64
	for _, b := range buckets {
		total200 += b.s200
		total503 += b.s503
		total409 += b.s409
		total400 += b.s400
		totalAll += len(b.lats)
		for _, l := range b.lats {
			sumLat += l
		}
	}
	avgLat := 0.0
	if totalAll > 0 {
		avgLat = math.Round((sumLat/float64(totalAll))*10) / 10
	}

	fmt.Println(line)
	fmt.Println("✅ Load simulation completed.")
	fmt.Printf("Summary: Total Requests=%d, 200 OK=%d, 503 Crashes=%d, 409 Guardrail Locks=%d, Out-of-Stock=%d, Avg Latency=%.1fms\n",
		totalAll, total200, total503, total409, total400, avgLat)
	fmt.Println(line)
}
