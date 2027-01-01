package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rsfree/aivideomaker2api/internal/apierr"
	"github.com/rsfree/aivideomaker2api/internal/upstream"
)

func newProxyTestPool(t *testing.T, dir, tmpl string, names ...string) *Pool {
	t.Helper()
	for _, name := range names {
		spec := Spec{Name: name, Cookie: "auth_session=test-session-" + name}
		raw, _ := json.Marshal(spec)
		if err := os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o600); err != nil {
			t.Fatalf("write spec: %v", err)
		}
	}
	p, err := New(Options{
		AuthDir:        dir,
		MaxInFlight:    2, // 显式非 0：禁止后台额度探测
		AcquireTimeout: 200 * time.Millisecond,
		ProxyTemplate:  tmpl,
		Upstream:       upstream.Config{BaseURL: "http://127.0.0.1:1", TrustEnv: false},
	}, func(string, ...any) {})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

func TestRenderProxyTemplate(t *testing.T) {
	got := renderProxyTemplate("socks5h://avm-{name}:pw@host:2090", "KolsonCora1961")
	if got != "socks5h://avm-KolsonCora1961:pw@host:2090" {
		t.Errorf("got %q", got)
	}
	// 特殊字符清洗成 '-'，且首尾标点剥掉，避免产出代理服务端不接受的非法用户名。
	got = renderProxyTemplate("socks5://u-{name}@h:1", " a@b/c ")
	if got != "socks5://u-a-b-c@h:1" {
		t.Errorf("sanitized got %q", got)
	}
	if got := renderProxyTemplate("socks5://u-{name}@h:1", "@@@"); got != "socks5://u-acc@h:1" {
		t.Errorf("fallback got %q", got)
	}
	if got := renderProxyTemplate("", "acc1"); got != "" {
		t.Errorf("empty template must return empty, got %q", got)
	}
}

func TestMaskProxyURL(t *testing.T) {
	masked := maskProxyURL("socks5h://avm-a:supersecret@137.175.102.252:2090")
	if strings.Contains(masked, "supersecret") || !strings.Contains(masked, "redacted") {
		t.Errorf("password leaked in mask: %q", masked)
	}
	if got := maskProxyURL(""); got != "" {
		t.Errorf("empty mask = %q", got)
	}
}

func TestPoolProxyTemplateAndExplicitPrecedence(t *testing.T) {
	dir := t.TempDir()
	p := newProxyTestPool(t, dir, "socks5h://avm-{name}:poolpw@127.0.0.1:2090", "acc1")

	explicit := "socks5h://explicit-user:epw@127.0.0.1:2091"
	if err := p.Add(Spec{Name: "acc2", Cookie: "auth_session=cookie-acc2-unique", ProxyURL: explicit}); err != nil {
		t.Fatalf("Add acc2 with explicit proxy: %v", err)
	}
	// 第三个号：走模板
	if err := p.Add(Spec{Name: "acc3", Cookie: "auth_session=cookie-acc3-unique"}); err != nil {
		t.Fatalf("Add acc3 from template: %v", err)
	}

	views := map[string]View{}
	for _, v := range p.Snapshot() {
		views[v.Name] = v
	}
	if got := views["acc1"].Proxy; got != "socks5://avm-acc1:redacted@127.0.0.1:2090" {
		t.Errorf("acc1 template proxy masked = %q", got)
	}
	if got := views["acc2"].Proxy; got != "socks5://explicit-user:redacted@127.0.0.1:2091" {
		t.Errorf("acc2 explicit proxy masked = %q", got)
	}
	if views["acc2"].Proxy == views["acc3"].Proxy {
		t.Errorf("two accounts ended up on the same proxy: %q", views["acc2"].Proxy)
	}

	// 显式 proxy_url 落盘；切换 enabled 后也不丢
	raw, err := os.ReadFile(filepath.Join(dir, "acc2.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "127.0.0.1:2091") {
		t.Errorf("proxy_url not persisted in acc2.json: %s", raw)
	}
	if err := p.SetEnabled("acc2", false); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(filepath.Join(dir, "acc2.json"))
	var spec Spec
	_ = json.Unmarshal(raw, &spec)
	if spec.ProxyURL != explicit || spec.IsEnabled() {
		t.Errorf("SetEnabled round-trip lost proxy_url or enabled flag: %+v", spec)
	}
}

func TestPoolRejectsSharedOrInvalidProxy(t *testing.T) {
	dir := t.TempDir()
	p := newProxyTestPool(t, dir, "", "acc1")
	if err := p.Add(Spec{
		Name: "dup1", Cookie: "auth_session=cookie-dup-1",
		ProxyURL: "socks5h://same-user:pw@127.0.0.1:2090",
	}); err != nil {
		t.Fatalf("first distinct proxy must succeed: %v", err)
	}

	// 共用同一个代理 URL（用户名不同大小写/尾部斜杠规范化后相同）→ 拒绝，且不写文件。
	err := p.Add(Spec{
		Name: "dup2", Cookie: "auth_session=cookie-dup-2",
		ProxyURL: "socks5://same-user:pw@127.0.0.1:2090",
	})
	if err == nil || !strings.Contains(err.Error(), "独立出口") {
		t.Fatalf("duplicate proxy URL must be rejected, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "dup2.json")); !os.IsNotExist(statErr) {
		t.Errorf("rejected account must NOT be written to disk (stat err=%v)", statErr)
	}

	// 模板派生出相同 URL（两个名字清洗后一样）也必须挡住。
	p2 := newProxyTestPool(t, t.TempDir(), "socks5h://avm-{name}:pw@127.0.0.1:2090")
	if err := p2.Add(Spec{Name: "a@b", Cookie: "auth_session=cookie-ab-1"}); err != nil {
		t.Fatalf("first a@b add: %v", err)
	}
	if err := p2.Add(Spec{Name: "a-b", Cookie: "auth_session=cookie-ab-2"}); err == nil {
		t.Fatal("template collision producing identical proxy must be rejected")
	}

	// 非法代理协议拒绝且不写文件
	if err := p.Add(Spec{
		Name: "bad", Cookie: "auth_session=cookie-bad-1", ProxyURL: "ftp://127.0.0.1:21",
	}); err == nil {
		t.Fatal("ftp proxy must be rejected")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "bad.json")); !os.IsNotExist(statErr) {
		t.Error("invalid proxy account must not leave a file on disk")
	}
}

func TestReportFailureOnBannedDisablesAndPersists(t *testing.T) {
	dir := t.TempDir()
	p := newTestPool(t, dir, "acc1", "acc2")
	err := apierr.NewUpstream("ai.minimaxH3", "The account has been banned", "FORBIDDEN", 403)
	p.ReportFailure("acc1", err)

	acc, _ := p.Account("acc1")
	if acc.Enabled {
		t.Error("banned account must be disabled in memory")
	}
	got, acqErr := p.Acquire(context.Background())
	if acqErr != nil || got.Name != "acc2" {
		t.Fatalf("Acquire after disabling banned acc1 = (%v, %v), want acc2", got, acqErr)
	}
	got.Queue.Release()

	raw, readErr := os.ReadFile(filepath.Join(dir, "acc1.json"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	var spec Spec
	if jsonErr := json.Unmarshal(raw, &spec); jsonErr != nil {
		t.Fatal(jsonErr)
	}
	if spec.IsEnabled() {
		t.Errorf("enabled=false was not persisted: %s", raw)
	}
}

func TestProbeOnBannedDisablesAccount(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "credits.getCredits") {
			w.Header().Set("content-type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`[{"error":{"json":{"message":"The account has been banned","code":-32003,"data":{"code":"FORBIDDEN","httpStatus":403}}}}]`))
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`[{"result":{"data":{"json":{}}}}]`))
	}))
	defer site.Close()

	dir := t.TempDir()
	spec := Spec{Name: "banned-acc", Cookie: "auth_session=test-session-banned"}
	raw, _ := json.Marshal(spec)
	_ = os.WriteFile(filepath.Join(dir, "banned-acc.json"), raw, 0o600)

	p, err := New(Options{
		AuthDir: dir, MaxInFlight: 2, AcquireTimeout: 100 * time.Millisecond,
		Upstream: upstream.Config{BaseURL: site.URL, TrustEnv: false, ProbeTimeout: 2 * time.Second},
	}, func(string, ...any) {})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	err = p.Probe(context.Background(), "banned-acc")
	if err == nil || !upstream.IsAccountBanned(err) {
		t.Fatalf("Probe should return banned error, got %v", err)
	}
	acc, _ := p.Account("banned-acc")
	if acc.Enabled {
		t.Fatal("Probe on banned account did not disable it")
	}
	rawDisk, _ := os.ReadFile(filepath.Join(dir, "banned-acc.json"))
	var diskSpec Spec
	_ = json.Unmarshal(rawDisk, &diskSpec)
	if diskSpec.IsEnabled() {
		t.Error("Probe auto-disable was not persisted to disk")
	}
}
