package cpa

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wenbaolu6666-design/cpa-plugin-qwenwork/internal/pluginapi"
)

type accountContext struct {
	Data struct {
		Plan struct {
			Name            string  `json:"name"`
			IsPersonal      bool    `json:"is_personal_version"`
			NextRefreshDate *string `json:"next_refresh_date"`
			NextDueDate     *string `json:"next_due_date"`
		} `json:"plan"`
		Quota struct {
			Remaining *float64 `json:"remaining"`
			Total     *float64 `json:"total"`
		} `json:"quota"`
	} `json:"data"`
}

type walletBalance struct {
	TotalBalance *float64 `json:"total_balance"`
}

type activeWallet struct {
	Balance *float64 `json:"balance"`
	ValidTo string   `json:"valid_to"`
}

type walletsResponse struct {
	Data struct {
		ActiveWallets struct {
			Wallets []activeWallet `json:"wallets"`
		} `json:"active_wallets"`
		DailyCredits    walletBalance `json:"daily_credits"`
		LongtermCredits walletBalance `json:"longterm_credits"`
		MonthlyCredits  walletBalance `json:"monthly_credits"`
	} `json:"data"`
}

// upstreamStatusError reports a non-200 upstream response so callers can react to
// authentication failures (401/403) instead of only seeing an opaque message.
type upstreamStatusError struct {
	status int
}

func (e *upstreamStatusError) Error() string {
	return fmt.Sprintf("HTTP %d", e.status)
}

func (e *upstreamStatusError) StatusCode() int {
	return e.status
}

func fetchJSON(p *Plugin, cred *credential, url string, out any) error {
	req, err := http.NewRequestWithContext(p.ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("authorization", "Bearer "+cred.token)
	req.Header.Set("accept", "application/json")
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &upstreamStatusError{status: resp.StatusCode}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

func fetchQuotaData(p *Plugin, cred *credential) (accountContext, walletsResponse, error) {
	var acct accountContext
	var wallets walletsResponse
	if err := fetchJSON(p, cred, cred.origin+"/api/v1/adapter/user/account-context?include=user,plan,quota", &acct); err != nil {
		return acct, wallets, fmt.Errorf("查询账户失败: %w", err)
	}
	if err := fetchJSON(p, cred, cred.origin+"/api/v1/adapter/user/wallets", &wallets); err != nil {
		return acct, walletsResponse{}, nil
	}
	return acct, wallets, nil
}

func (p *Plugin) handleQuotaIdentifier() (any, error) {
	return rpcIdentifierResponse{Identifier: ProviderID, Identifiers: []string{ProviderID}, CredentialProviders: []string{ProviderID}}, nil
}

func (p *Plugin) handleQuotaDescribe() (any, error) {
	return pluginapi.QuotaDescribeResponse{
		SupportedProviders: []string{ProviderID},
		DisplayName:        "千问办公额度",
		SupportsReset:      false,
	}, nil
}

func (p *Plugin) handleQuotaFetch(raw []byte) (any, error) {
	var req pluginapi.QuotaFetchRequest
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &req)
	}
	cred, err := credentialFromStorage(req.StorageJSON, p.Config())
	if err != nil {
		return nil, fmt.Errorf("凭据不可用: %w", err)
	}
	acct, wallets, err := fetchQuotaData(p, cred)
	if err != nil {
		return nil, err
	}
	planName := acct.Data.Plan.Name
	if planName == "" {
		planName = "千问办公"
	}
	groups := quotaGroups(req.AuthID, acct, wallets)
	var summary []pluginapi.QuotaMetric
	if len(groups) == 0 {
		summary = fallbackQuotaSummary(acct)
	}
	return pluginapi.QuotaFetchResponse{
		Subscription: &pluginapi.QuotaSubscription{Plan: planName, TierName: planName},
		Summary:      summary,
		Groups:       groups,
	}, nil
}

func fallbackQuotaSummary(acct accountContext) []pluginapi.QuotaMetric {
	summary := make([]pluginapi.QuotaMetric, 0, 2)
	appendPoints := func(key, label string, balance *float64) {
		if balance == nil {
			return
		}
		summary = append(summary, pluginapi.QuotaMetric{
			Key: key, Label: label, Value: math.Round(*balance*100) / 100, Unit: "积分", Format: "number",
		})
	}
	appendPoints("remaining", "可用总额", acct.Data.Quota.Remaining)
	appendPoints("total", "总额度", acct.Data.Quota.Total)
	return summary
}

func parseQuotaTime(raw string, cstZone *time.Location) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	if t, err := time.ParseInLocation("2006-01-02", s, cstZone); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func resolveMonthlyResetTime(acct accountContext, wallets walletsResponse, now time.Time) string {
	cstZone := time.FixedZone("CST", 8*3600)
	nowCST := now.In(cstZone)
	monthlyBal := 0.0
	if wallets.Data.MonthlyCredits.TotalBalance != nil {
		monthlyBal = *wallets.Data.MonthlyCredits.TotalBalance
	}

	var matched time.Time
	var earliest time.Time
	for _, w := range wallets.Data.ActiveWallets.Wallets {
		t, ok := parseQuotaTime(w.ValidTo, cstZone)
		if !ok || !t.After(nowCST.Add(-time.Minute)) {
			continue
		}
		if w.Balance != nil && math.Abs(*w.Balance-monthlyBal) < 0.01 && (matched.IsZero() || t.Before(matched)) {
			matched = t
		}
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	if !matched.IsZero() {
		return matched.Format(time.RFC3339)
	}
	for _, ptr := range []*string{acct.Data.Plan.NextRefreshDate, acct.Data.Plan.NextDueDate} {
		if ptr == nil {
			continue
		}
		if t, ok := parseQuotaTime(*ptr, cstZone); ok && t.After(nowCST.Add(-time.Minute)) {
			return t.Format(time.RFC3339)
		}
	}
	if !earliest.IsZero() && earliest.Sub(nowCST) <= 45*24*time.Hour {
		return earliest.Format(time.RFC3339)
	}
	return time.Date(nowCST.Year(), nowCST.Month()+1, 1, 0, 0, 0, 0, cstZone).Format(time.RFC3339)
}

func walletRemaining(authID string, wallets walletsResponse) (monthly, other *float64) {
	monthlyBalance := wallets.Data.MonthlyCredits.TotalBalance
	otherBalance := wallets.Data.LongtermCredits.TotalBalance
	if monthlyBalance == nil || otherBalance == nil {
		return nil, nil
	}
	baseline := loadBaseline()
	monthlyPeak := peakOf(baseline, authID+":月度", *monthlyBalance)
	otherPeak := peakOf(baseline, authID+":长期", *otherBalance)
	monthlyValue := fraction(*monthlyBalance, monthlyPeak)
	otherValue := fraction(*otherBalance, otherPeak)
	raw, _ := json.MarshalIndent(baseline, "", "  ")
	_ = os.WriteFile(baselinePath(), raw, 0o644)
	return &monthlyValue, &otherValue
}

func quotaGroups(authID string, acct accountContext, wallets walletsResponse) []pluginapi.QuotaGroup {
	monthlyRemaining, otherRemaining := walletRemaining(authID, wallets)
	if monthlyRemaining == nil || otherRemaining == nil {
		return nil
	}
	cstZone := time.FixedZone("CST", 8*3600)
	now := time.Now().In(cstZone)
	var buckets []pluginapi.QuotaBucket

	if dailyBalance := wallets.Data.DailyCredits.TotalBalance; dailyBalance != nil && *dailyBalance > 0 {
		baseline := loadBaseline()
		dailyPeak := peakOf(baseline, authID+":每日", *dailyBalance)
		dailyValue := fraction(*dailyBalance, dailyPeak)
		raw, _ := json.MarshalIndent(baseline, "", "  ")
		_ = os.WriteFile(baselinePath(), raw, 0o644)
		nextDay := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, cstZone)
		buckets = append(buckets, pluginapi.QuotaBucket{
			Window:            "每日积分",
			RemainingFraction: dailyValue,
			ResetTime:         nextDay.Format(time.RFC3339),
			Description:       fmt.Sprintf("余额 %.2f 积分 · 剩余约 %.0f%%", *dailyBalance, dailyValue*100),
		})
	}

	monthlyBalance := wallets.Data.MonthlyCredits.TotalBalance
	buckets = append(buckets, pluginapi.QuotaBucket{
		Window:            "月度订阅积分",
		RemainingFraction: *monthlyRemaining,
		ResetTime:         resolveMonthlyResetTime(acct, wallets, now),
		Description:       fmt.Sprintf("余额 %.2f 积分 · 剩余约 %.0f%%", *monthlyBalance, *monthlyRemaining*100),
	})

	otherBalance := wallets.Data.LongtermCredits.TotalBalance
	if *otherBalance > 0 {
		buckets = append(buckets, pluginapi.QuotaBucket{
			Window:            "其他积分",
			RemainingFraction: *otherRemaining,
			Description:       fmt.Sprintf("余额 %.2f 积分 · 剩余约 %.0f%%", *otherBalance, *otherRemaining*100),
		})
	}

	// 置空 DisplayName 并移除与桶重复的 Summary，启用客户端标准月度固定窗口三栏面板
	return []pluginapi.QuotaGroup{{Buckets: buckets}}
}

type baselineFile struct {
	Peaks map[string]float64 `json:"peaks"`
}

func baselinePath() string {
	dir, err := os.UserCacheDir()
	if err != nil || dir == "" {
		dir = os.TempDir()
	}
	dir = filepath.Join(dir, "cpa-plugin-qwenwork")
	_ = os.MkdirAll(dir, 0o755)
	return filepath.Join(dir, "quota-baseline.json")
}

func loadBaseline() baselineFile {
	baseline := baselineFile{Peaks: map[string]float64{}}
	if raw, err := os.ReadFile(baselinePath()); err == nil {
		_ = json.Unmarshal(raw, &baseline)
	}
	if baseline.Peaks == nil {
		baseline.Peaks = map[string]float64{}
	}
	return baseline
}

func peakOf(baseline baselineFile, key string, value float64) float64 {
	peak := baseline.Peaks[key]
	if value > peak {
		peak = value
	}
	baseline.Peaks[key] = peak
	return peak
}

func fraction(value, peak float64) float64 {
	if peak <= 0 {
		return 0
	}
	remaining := value / peak
	if remaining < 0 {
		remaining = 0
	}
	if remaining > 1 {
		remaining = 1
	}
	return math.Round(remaining*10000) / 10000
}
