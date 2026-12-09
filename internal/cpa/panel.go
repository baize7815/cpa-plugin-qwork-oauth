package cpa

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/wenbaolu6666-design/cpa-plugin-qwenwork/internal/pluginabi"
	"github.com/wenbaolu6666-design/cpa-plugin-qwenwork/internal/pluginapi"
)

func dirExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

// resolveOAuthDir picks the directory that holds qwenwork-*.json credential files.
// Cloud deployments rarely keep the ../oauth layout relative to the plugin working
// directory, so the configured auth_dir and the host-reported auth directory are
// consulted before the legacy relative candidates.
func (p *Plugin) resolveOAuthDir() string {
	candidates := make([]string, 0, 8)
	if dir := strings.TrimSpace(p.Config().AuthDir); dir != "" {
		candidates = append(candidates, dir)
	}
	if dir := strings.TrimSpace(p.getHostAuthDir()); dir != "" {
		candidates = append(candidates, dir)
	}
	candidates = append(candidates, "../oauth", "../../oauth", "oauth", "auths", "../auths")
	for _, candidate := range candidates {
		if dirExists(candidate) {
			return candidate
		}
	}
	return "../oauth"
}

type hostAuthEntry struct {
	AuthIndex string `json:"auth_index"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	FileName  string `json:"file_name"`
	Path      string `json:"path"`
	Provider  string `json:"provider"`
	Type      string `json:"type"`
	Disabled  bool   `json:"disabled"`
}

type storedCredential struct {
	doc      credentialFile
	raw      []byte
	path     string
	fromHost bool
}

// listStoredCredentials returns every QWork credential the host knows about,
// falling back to scanning the resolved auth directory. Querying the host is what
// makes the panel work in containers, where the plugin cannot guess where the
// kernel keeps its credential files.
func (p *Plugin) listStoredCredentials(hostCallbackID string) []storedCredential {
	var out []storedCredential
	seen := map[string]bool{}

	if hostCallbackID != "" {
		listReq := map[string]any{"host_callback_id": hostCallbackID}
		if rawResp, err := p.callHost(pluginabi.MethodHostAuthList, listReq); err == nil {
			var env struct {
				OK     bool `json:"ok"`
				Result struct {
					Files []hostAuthEntry `json:"files"`
					Auths []hostAuthEntry `json:"auths"`
				} `json:"result"`
			}
			if json.Unmarshal(rawResp, &env) == nil && env.OK {
				entries := append(append([]hostAuthEntry{}, env.Result.Files...), env.Result.Auths...)
				for _, item := range entries {
					if item.Path != "" {
						p.rememberHostAuthDir(filepath.Dir(item.Path))
					}
					fileName := firstNonEmpty(item.Name, item.FileName, filepath.Base(item.Path))
					if !strings.EqualFold(item.Provider, ProviderID) &&
						!strings.EqualFold(item.Type, ProviderID) &&
						!strings.HasPrefix(strings.ToLower(fileName), ProviderID+"-") {
						continue
					}
					var rawDoc json.RawMessage
					if index := strings.TrimSpace(item.AuthIndex); index != "" {
						getReq := map[string]any{
							"auth_index":       index,
							"host_callback_id": hostCallbackID,
						}
						if rawGet, errGet := p.callHost(pluginabi.MethodHostAuthGet, getReq); errGet == nil {
							var getEnv struct {
								OK     bool `json:"ok"`
								Result struct {
									JSON json.RawMessage `json:"json"`
								} `json:"result"`
							}
							if json.Unmarshal(rawGet, &getEnv) == nil && getEnv.OK {
								rawDoc = getEnv.Result.JSON
							}
						}
					}
					if len(rawDoc) == 0 && strings.TrimSpace(item.Path) != "" {
						if b, errRead := os.ReadFile(item.Path); errRead == nil {
							rawDoc = b
						}
					}
					if len(rawDoc) == 0 {
						continue
					}
					var doc credentialFile
					if json.Unmarshal(rawDoc, &doc) != nil {
						continue
					}
					doc.Disabled = doc.Disabled || item.Disabled
					if doc.AccountID == "" && fileName != "" {
						doc.AccountID = strings.TrimSuffix(fileName, ".json")
					}
					key := firstNonEmpty(doc.AccountID, fileName, item.AuthIndex, item.ID)
					if key == "" || seen[key] {
						continue
					}
					seen[key] = true
					out = append(out, storedCredential{doc: doc, raw: rawDoc, path: item.Path, fromHost: true})
				}
			}
		}
	}

	dir := p.resolveOAuthDir()
	files, _ := filepath.Glob(filepath.Join(dir, ProviderID+"-*.json"))
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var doc credentialFile
		if json.Unmarshal(raw, &doc) != nil {
			continue
		}
		base := strings.TrimSuffix(filepath.Base(f), ".json")
		if doc.AccountID == "" {
			doc.AccountID = base
		}
		key := firstNonEmpty(doc.AccountID, base)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, storedCredential{doc: doc, raw: raw, path: f})
	}
	return out
}

type panelCredentialResult struct {
	cred   *credential
	doc    *credentialFile
	total  int
	source string
}

func (p *Plugin) panelCredential(hostCallbackID string) (*panelCredentialResult, error) {
	cfg := p.Config()
	stored := p.listStoredCredentials(hostCallbackID)
	for _, item := range stored {
		if item.doc.Disabled {
			continue
		}
		cred, err := credentialFromStorage(item.raw, cfg)
		if err != nil {
			continue
		}
		doc := item.doc
		source := "dir"
		if item.fromHost {
			source = "host"
		}
		return &panelCredentialResult{cred: cred, doc: &doc, total: len(stored), source: source}, nil
	}
	if len(stored) > 0 {
		return nil, fmt.Errorf("已找到 %d 个千问办公凭据，但全部已停用或不可用", len(stored))
	}
	cred, err := credentialFromStorage(nil, cfg)
	if err != nil {
		return nil, err
	}
	return &panelCredentialResult{
		cred:   cred,
		doc:    &credentialFile{AuthKind: "local", AuthDir: cfg.AuthDir},
		source: "local",
	}, nil
}

// persistCredentialDoc writes a refreshed credential back through the host so the
// kernel and the panel stay in sync; it falls back to the resolved auth directory
// when the host callback is unavailable.
func (p *Plugin) persistCredentialDoc(hostCallbackID string, doc credentialFile) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(doc.AccountID)
	if name == "" {
		name = ProviderID + "-" + shortHash(doc.Token)
	}
	if !strings.HasSuffix(name, ".json") {
		name += ".json"
	}
	saveReq := map[string]any{"name": name, "json": json.RawMessage(raw)}
	if hostCallbackID != "" {
		saveReq["host_callback_id"] = hostCallbackID
	}
	if respBytes, err := p.callHost(pluginabi.MethodHostAuthSave, saveReq); err == nil {
		var env pluginabi.Envelope
		if json.Unmarshal(respBytes, &env) == nil && env.OK {
			return nil
		}
	}
	dir := p.resolveOAuthDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+name+".tmp")
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name))
}

func (p *Plugin) handleManagementRegister(raw []byte) (any, error) {
	return pluginapi.ManagementRegistrationResponse{
		Routes: []pluginapi.ManagementRoute{
			{Method: http.MethodGet, Path: "/v0/management/qwenwork/api/state", Description: "QWork account, quota and model state"},
		},
		Resources: []pluginapi.ResourceRoute{
			{Path: "/panel", Menu: "千问办公", Description: "千问办公账号与额度面板（静态页面，通过管理鉴权读取数据）"},
			{Path: "/icon.png", Description: "QWork icon"},
		},
	}, nil
}

func (p *Plugin) handleManagementHandle(raw []byte) (any, error) {
	var req struct {
		pluginapi.ManagementRequest
		HostCallbackID string `json:"host_callback_id,omitempty"`
	}
	_ = json.Unmarshal(raw, &req)
	path := strings.ToLower(req.Path)
	if i := strings.IndexByte(path, '?'); i >= 0 {
		path = path[:i]
	}
	if strings.HasSuffix(path, "/icon.png") {
		h := http.Header{}
		h.Set("Content-Type", "image/png")
		h.Set("Cache-Control", "no-cache")
		return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: h, Body: iconBytes()}, nil
	}
	if strings.Contains(path, "/api/state") {
		return p.handlePanelState(req.HostCallbackID)
	}
	h := http.Header{}
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: h, Body: []byte(panelHTML)}, nil
}

type panelState struct {
	Account struct {
		Name string `json:"name"`
		ID   string `json:"id"`
		Kind string `json:"kind"`
	} `json:"account"`
	Plan         string   `json:"plan"`
	Quota        *float64 `json:"quota"`
	Monthly      *float64 `json:"monthly"`
	MonthlyShare *float64 `json:"monthlyShare"`
	Long         *float64 `json:"longterm"`
	LongShare    *float64 `json:"longtermShare"`
	Daily        *float64 `json:"daily"`
	Models       int      `json:"models"`
	Accounts     int      `json:"accounts"`
	Source       string   `json:"source,omitempty"`
	Refreshed    bool     `json:"refreshed,omitempty"`
	Error        string   `json:"error,omitempty"`
}

func isAuthFailure(err error) bool {
	var statusErr *upstreamStatusError
	if errors.As(err, &statusErr) {
		return statusErr.status == http.StatusUnauthorized || statusErr.status == http.StatusForbidden
	}
	return false
}

func (p *Plugin) handlePanelState(hostCallbackID string) (any, error) {
	var st panelState
	cfg := p.Config()
	result, err := p.panelCredential(hostCallbackID)
	if err != nil {
		st.Error = "凭据不可用: " + err.Error()
	} else {
		cred := result.cred
		doc := result.doc
		st.Accounts = result.total
		st.Source = result.source
		if doc != nil {
			st.Account.Name = firstNonEmpty(doc.DisplayName, doc.Label, doc.Name, doc.AccountID, "—")
			st.Account.ID = doc.AccountID
			st.Account.Kind = doc.AuthKind
			if st.Account.Kind == "" {
				st.Account.Kind = "local"
			}
		}
		acct, wallets, e := fetchQuotaData(p, cred)
		if e != nil && doc != nil && isAuthFailure(e) {
			if renewed, refreshErr := refreshOAuthDoc(*doc); refreshErr == nil {
				if raw, marshalErr := json.Marshal(renewed); marshalErr == nil {
					if renewedCred, credErr := credentialFromStorage(raw, cfg); credErr == nil {
						_ = p.persistCredentialDoc(hostCallbackID, renewed)
						cred = renewedCred
						doc = &renewed
						st.Refreshed = true
						acct, wallets, e = fetchQuotaData(p, cred)
					}
				}
			}
		}
		if e != nil {
			st.Error = e.Error()
		} else {
			st.Plan = acct.Data.Plan.Name
			st.Quota = acct.Data.Quota.Remaining
			st.Monthly = wallets.Data.MonthlyCredits.TotalBalance
			st.Long = wallets.Data.LongtermCredits.TotalBalance
			st.Daily = wallets.Data.DailyCredits.TotalBalance
			authID := ""
			if doc != nil {
				authID = doc.AccountID
			}
			st.MonthlyShare, st.LongShare = walletRemaining(authID, wallets)
		}
	}
	st.Models = len(StaticModels(strings.Trim(strings.TrimSpace(cfg.ModelPrefix), "/")))
	body, _ := json.Marshal(st)
	h := http.Header{}
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	return pluginapi.ManagementResponse{StatusCode: http.StatusOK, Headers: h, Body: body}, nil
}

const panelHTML = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>QWork OAuth</title>
<style>
:root{--bg:#0b0f16;--card:#121826;--line:#243047;--text:#e8eefc;--muted:#8b96ab;--accent:#34d399}
*{box-sizing:border-box}body{margin:0;background:radial-gradient(900px 400px at 20% -10%,rgba(52,211,153,.16),transparent 60%),var(--bg);color:var(--text);font:14px/1.55 "Segoe UI","Microsoft YaHei",system-ui}
.wrap{max-width:760px;margin:0 auto;padding:26px 18px 50px}
h1{font-size:20px;margin:0 0 16px}
.cards{display:grid;grid-template-columns:repeat(4,1fr);gap:12px;margin-bottom:14px}
.card{background:linear-gradient(180deg,#141b2b,#0f1420);border:1px solid var(--line);border-radius:14px;padding:14px 16px}
.label{font-size:12px;color:var(--muted)}.value{font-size:22px;font-weight:650;margin-top:4px}
.muted{color:var(--muted)}input{background:#0d121b;border:1px solid var(--line);color:var(--text);border-radius:9px;padding:8px 10px;width:100%}
button{background:#1a2335;color:var(--text);border:1px solid var(--line);border-radius:9px;padding:8px 14px;cursor:pointer}
@media(max-width:720px){.cards{grid-template-columns:1fr 1fr}}
</style></head><body><div class="wrap">
<h1>千问办公</h1>
<form id="auth" class="card" style="display:none;margin-bottom:14px">
  <label class="label" for="key">管理密钥</label>
  <div style="display:flex;gap:8px;margin-top:8px"><input id="key" type="password" placeholder="粘贴 CPA 管理密钥" required><button type="submit">确定</button></div>
  <p class="muted" style="font-size:12px">数据通过 /v0/management/qwenwork/api/state 读取，需要管理密钥。</p>
</form>
<div class="cards">
  <div class="card"><div class="label">总剩余额度</div><div class="value" id="quota">—</div></div>
  <div class="card"><div class="label">每月订阅积分</div><div class="value" id="monthly">—</div><div class="label" id="monthlyShare"></div></div>
  <div class="card"><div class="label">其他积分</div><div class="value" id="long">—</div><div class="label" id="longShare"></div></div>
  <div class="card"><div class="label">每日额度</div><div class="value" id="daily">—</div></div>
</div>
<div class="card"><div class="label">账号</div><div id="account" style="margin-top:6px">—</div><div class="muted" id="meta" style="font-size:12px"></div></div>
<div class="card" style="margin-top:14px"><div class="label">状态</div><div id="status" class="muted" style="margin-top:6px">加载中…</div></div>
</div>
<script>
const KEY_NAMES=['cli-proxy-auth','managementKey','management_key','management-key'];
const MANUAL_KEY_NAME='qwenwork.managementKey';
const authForm=document.getElementById('auth');
const keyInput=document.getElementById('key');
const statusElement=document.getElementById('status');
const numberFormat=new Intl.NumberFormat('zh-CN',{maximumFractionDigits:2});
const balanceText=value=>Number.isFinite(value)?numberFormat.format(value):'—';
const shareText=value=>Number.isFinite(value)?('剩余约 '+numberFormat.format(value)+'%'):'';
function parseStoredKey(value){
  if(!value) return '';
  const raw=value.trim();
  let entry;
  try{entry=JSON.parse(raw);}catch(e){
    return raw.startsWith('{')||raw.startsWith('[')?'':raw;
  }
  if(typeof entry==='string') return entry.trim();
  if(entry&&typeof entry==='object'){
    for(const key of [entry.state?.managementKey,entry.managementKey,entry.management_key,entry.key,entry.token,entry.secret]){
      if(typeof key==='string'&&key.trim()) return key.trim();
    }
    return '';
  }
  return raw;
}
function readStoredKey(){
  const manualKey=sessionStorage.getItem(MANUAL_KEY_NAME)||localStorage.getItem(MANUAL_KEY_NAME);
  if(manualKey) return manualKey;
  for(const name of KEY_NAMES){
    const key=parseStoredKey(localStorage.getItem(name))||parseStoredKey(sessionStorage.getItem(name));
    if(key) return key;
  }
  return '';
}
function clearManualKey(){
  sessionStorage.removeItem(MANUAL_KEY_NAME);
  localStorage.removeItem(MANUAL_KEY_NAME);
}
async function load(){
  try{
    const key=readStoredKey();
    if(!key){
      authForm.style.display='block';
      statusElement.textContent='需要管理密钥';
      return;
    }
    authForm.style.display='none';
    statusElement.textContent='加载中…';
    const r=await fetch('/v0/management/qwenwork/api/state',{headers:{Authorization:'Bearer '+key,'X-Management-Key':key}});
    if(r.status===401||r.status===403){
      clearManualKey();
      authForm.style.display='block';
      statusElement.textContent='管理密钥无效';
      return;
    }
    if(!r.ok) throw new Error('HTTP '+r.status);
    const d=await r.json();
    document.getElementById('quota').textContent=balanceText(d.quota);
    document.getElementById('monthly').textContent=balanceText(d.monthly);
    document.getElementById('long').textContent=balanceText(d.longterm);
    document.getElementById('daily').textContent=balanceText(d.daily);
    document.getElementById('monthlyShare').textContent=shareText(d.monthlyShare);
    document.getElementById('longShare').textContent=shareText(d.longtermShare);
    document.getElementById('account').textContent=(d.account&&d.account.name)||'—';
    const extras=[];
    if(d.accounts>1) extras.push('共 '+d.accounts+' 个账号');
    if(d.source==='host') extras.push('宿主凭据');
    if(d.refreshed) extras.push('已自动续期');
    document.getElementById('meta').textContent='套餐 '+(d.plan||'—')+' · 认证 '+(d.account&&d.account.kind||'—')+' · '+(d.models||0)+' 个模型'+(extras.length?' · '+extras.join(' · '):'');
    statusElement.textContent=d.error?('错误：'+d.error):'正常';
  }catch(e){statusElement.textContent='请求失败：'+e.message;}
}
authForm.addEventListener('submit',event=>{
  event.preventDefault();
  const key=keyInput.value.trim();
  if(!key) return;
  sessionStorage.setItem(MANUAL_KEY_NAME,key);
  keyInput.value='';
  return load().then(()=>{
    if(statusElement.textContent==='正常') localStorage.setItem(MANUAL_KEY_NAME,key);
  });
});
load();
</script></body></html>`
