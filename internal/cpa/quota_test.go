package cpa

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-qwenwork/internal/pluginapi"
)

type quotaBucketExpectation struct {
	window      string
	description string
	fraction    float64
	resetTime   string
}

func TestQuotaFetchWalletShares(t *testing.T) {
	futureValidTo := time.Now().Add(15 * 24 * time.Hour).In(time.FixedZone("CST", 8*3600)).Truncate(time.Second).Format(time.RFC3339)
	testCases := []struct {
		name         string
		account      string
		wallets      string
		walletStatus int
		wantSummary  []pluginapi.QuotaMetric
		wantBuckets  []quotaBucketExpectation
	}{
		{
			name:        "free plan anchors resetTime from active_wallets and shows nonzero longterm bucket without duplicate summary",
			account:     `{"data":{"quota":{"remaining":2075.1254,"total":null,"used":null}}}`,
			wallets:     `{"data":{"active_wallets":{"wallets":[{"balance":100,"valid_to":"` + futureValidTo + `"}]},"monthly_credits":{"total_balance":100},"longterm_credits":{"total_balance":1975.1254},"daily_credits":{"total_balance":0}}}`,
			wantSummary: nil,
			wantBuckets: []quotaBucketExpectation{
				{window: "月度订阅积分", description: "余额 100.00 积分 · 剩余约 100%", fraction: 1, resetTime: futureValidTo},
				{window: "其他积分", description: "余额 1975.13 积分 · 剩余约 99%", fraction: 0.9876},
			},
		},
		{
			name:        "known zero monthly still has monthly window and nonzero longterm bucket",
			account:     `{"data":{"quota":{"remaining":100,"total":150}}}`,
			wallets:     `{"data":{"monthly_credits":{"total_balance":0},"longterm_credits":{"total_balance":100}}}`,
			wantSummary: nil,
			wantBuckets: []quotaBucketExpectation{
				{window: "月度订阅积分", description: "余额 0.00 积分 · 剩余约 0%", fraction: 0},
				{window: "其他积分", description: "余额 100.00 积分 · 剩余约 5%", fraction: 0.05},
			},
		},
		{
			name:        "zero longterm balance folds empty other bucket and keeps clean monthly window",
			account:     `{"data":{"quota":{"remaining":0}}}`,
			wallets:     `{"data":{"monthly_credits":{"total_balance":0},"longterm_credits":{"total_balance":0},"daily_credits":{"total_balance":0}}}`,
			wantSummary: nil,
			wantBuckets: []quotaBucketExpectation{
				{window: "月度订阅积分", description: "余额 0.00 积分 · 剩余约 0%", fraction: 0},
			},
		},
		{
			name:        "missing wallet has no progress buckets",
			account:     `{"data":{"quota":{}}}`,
			wallets:     `{"data":{"monthly_credits":{"total_balance":null},"longterm_credits":{"total_balance":10}}}`,
			wantSummary: []pluginapi.QuotaMetric{},
		},
		{
			name:         "wallet request failure preserves fallback account balance in summary",
			account:      `{"data":{"quota":{"remaining":30}}}`,
			walletStatus: http.StatusBadGateway,
			wantSummary: []pluginapi.QuotaMetric{
				{Key: "remaining", Label: "可用总额", Value: 30, Unit: "积分", Format: "number"},
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			cacheDir := t.TempDir()
			t.Setenv("LOCALAPPDATA", cacheDir)
			t.Setenv("XDG_CACHE_HOME", cacheDir)
			t.Setenv("HOME", cacheDir)
			if err := os.WriteFile(baselinePath(), []byte(`{"peaks":{"fixture:月度":100,"fixture:长期":2000}}`), 0o644); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.URL.Path {
				case "/api/v1/adapter/user/account-context":
					_, _ = io.WriteString(writer, testCase.account)
				case "/api/v1/adapter/user/wallets":
					if testCase.walletStatus != 0 {
						writer.WriteHeader(testCase.walletStatus)
					}
					_, _ = io.WriteString(writer, testCase.wallets)
				default:
					t.Errorf("unexpected upstream path %q", request.URL.Path)
					http.NotFound(writer, request)
				}
			}))
			defer server.Close()
			storage, err := json.Marshal(credentialFile{Token: "fixture", Origin: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(pluginapi.QuotaFetchRequest{AuthID: "fixture", StorageJSON: storage})
			if err != nil {
				t.Fatal(err)
			}
			result, err := NewPlugin(nil).handleQuotaFetch(raw)
			if err != nil {
				t.Fatal(err)
			}
			quota := result.(pluginapi.QuotaFetchResponse)
			if !reflect.DeepEqual(quota.Summary, testCase.wantSummary) {
				t.Fatalf("unexpected summary: %+v; want %+v", quota.Summary, testCase.wantSummary)
			}
			if len(testCase.wantBuckets) == 0 {
				if len(quota.Groups) != 0 {
					t.Fatalf("unexpected quota groups: %+v", quota.Groups)
				}
				return
			}
			if len(quota.Groups) != 1 || quota.Groups[0].DisplayName != "" || len(quota.Groups[0].Buckets) != len(testCase.wantBuckets) {
				t.Fatalf("unexpected quota groups: %+v", quota.Groups)
			}
			for index, want := range testCase.wantBuckets {
				bucket := quota.Groups[0].Buckets[index]
				if bucket.Window != want.window || bucket.Description != want.description || math.Abs(bucket.RemainingFraction-want.fraction) > 1e-9 {
					t.Fatalf("bucket %d = %+v; want %+v", index, bucket, want)
				}
				if want.window == "月度订阅积分" {
					if bucket.ResetTime == "" {
						t.Fatalf("bucket %d expected non-empty ResetTime", index)
					}
					if want.resetTime != "" && bucket.ResetTime != want.resetTime {
						t.Fatalf("bucket %d ResetTime = %q, want %q", index, bucket.ResetTime, want.resetTime)
					}
				}
			}
		})
	}
}
