package upstream

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rsfree/aivideomaker2api/internal/apierr"
)

func TestParseProxyURL(t *testing.T) {
	u, err := ParseProxyURL("")
	if err != nil || u != nil {
		t.Fatalf("empty proxy must return (nil, nil), got (%v, %v)", u, err)
	}
	u, err = ParseProxyURL("  socks5h://avm-a:secret@127.0.0.1:2090  ")
	if err != nil {
		t.Fatalf("socks5h parse failed: %v", err)
	}
	if u.Scheme != "socks5" || u.Host != "127.0.0.1:2090" || u.User.Username() != "avm-a" {
		t.Errorf("unexpected normalized proxy URL: %s", u.String())
	}
	for _, scheme := range []string{"http://127.0.0.1:8080", "https://127.0.0.1:8443", "socks5://127.0.0.1:1080"} {
		if _, err := ParseProxyURL(scheme); err != nil {
			t.Errorf("%s should be accepted: %v", scheme, err)
		}
	}
	for _, bad := range []string{"ftp://127.0.0.1:21", "socks5h://", "://missing-scheme", "127.0.0.1:2090"} {
		if _, err := ParseProxyURL(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func TestIsAccountBanned(t *testing.T) {
	if !IsAccountBanned(apierr.NewUpstream("ai.minimaxH3", "The account has been banned", "FORBIDDEN", 403)) {
		t.Error("banned message must be classified as banned")
	}
	if !IsAccountBanned(errors.New("Account has been Suspended")) {
		t.Error("suspended marker (case-insensitive) must be classified as banned")
	}
	for _, notBanned := range []error{
		nil,
		errors.New("auth_session expired (401)"),
		errors.New("The queue is full"),
		errors.New("captcha required"),
	} {
		if IsAccountBanned(notBanned) {
			t.Errorf("%v must NOT be classified as banned", notBanned)
		}
	}
}

// socks5Seen 记录一次经测试代理转发的连接。
type socks5Seen struct {
	username string
	atyp     byte
	host     string
}

// startLoopbackSocks5 起一个**只允许回环目标**的最小 RFC1928/RFC1929 认证 SOCKS5 服务。
// 非回环目标一律拒绝（0x02 ruleset 拒绝），从物理上保证单测零外网。
func startLoopbackSocks5(t *testing.T, wantUser, wantPass string) (addr string, mu *sync.Mutex, seen *[]socks5Seen) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	mu = &sync.Mutex{}
	seen = &[]socks5Seen{}

	readExact := func(c net.Conn, n int) ([]byte, error) {
		b := make([]byte, n)
		_, err := io.ReadFull(c, b)
		return b, err
	}
	reply := func(c net.Conn, code byte) {
		_, _ = c.Write([]byte{0x05, code, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				hdr, err := readExact(c, 2)
				if err != nil || hdr[0] != 0x05 {
					return
				}
				if _, err := readExact(c, int(hdr[1])); err != nil {
					return
				}
				// 强制用户名口令认证（method 0x02）
				if _, err := c.Write([]byte{0x05, 0x02}); err != nil {
					return
				}
				ah, err := readExact(c, 2)
				if err != nil || ah[0] != 0x01 {
					return
				}
				ub, err := readExact(c, int(ah[1]))
				if err != nil {
					return
				}
				pl, err := readExact(c, 1)
				if err != nil {
					return
				}
				pb, err := readExact(c, int(pl[0]))
				if err != nil {
					return
				}
				if string(ub) != wantUser || string(pb) != wantPass {
					_, _ = c.Write([]byte{0x01, 0x01})
					return
				}
				if _, err := c.Write([]byte{0x01, 0x00}); err != nil {
					return
				}

				rh, err := readExact(c, 4)
				if err != nil || rh[1] != 0x01 {
					reply(c, 0x07)
					return
				}
				var host string
				switch rh[3] {
				case 0x01:
					b, err := readExact(c, 4)
					if err != nil {
						return
					}
					host = net.IP(b).String()
				case 0x03:
					lb, err := readExact(c, 1)
					if err != nil {
						return
					}
					b, err := readExact(c, int(lb[0]))
					if err != nil {
						return
					}
					host = string(b)
				case 0x04:
					b, err := readExact(c, 16)
					if err != nil {
						return
					}
					host = net.IP(b).String()
				default:
					reply(c, 0x08)
					return
				}
				portB, err := readExact(c, 2)
				if err != nil {
					return
				}
				port := int(binary.BigEndian.Uint16(portB))
				mu.Lock()
				*seen = append(*seen, socks5Seen{username: string(ub), atyp: rh[3], host: host})
				mu.Unlock()

				ip := net.ParseIP(host)
				if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
					reply(c, 0x02)
					return
				}
				upstreamConn, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 3*time.Second)
				if err != nil {
					reply(c, 0x05)
					return
				}
				defer upstreamConn.Close()
				reply(c, 0x00)
				_ = c.SetDeadline(time.Time{})
				_ = upstreamConn.SetDeadline(time.Time{})
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); _, _ = io.Copy(upstreamConn, c) }()
				go func() { defer wg.Done(); _, _ = io.Copy(c, upstreamConn) }()
				wg.Wait()
			}(conn)
		}
	}()
	return ln.Addr().String(), mu, seen
}

func TestAccountProxyRoutesTrafficAndFailsClosed(t *testing.T) {
	var siteHits atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siteHits.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`[{"result":{"data":{"json":{"totalRemaining":123}}}}]`))
	}))
	defer site.Close()

	addr, mu, seen := startLoopbackSocks5(t, "avm-acc1", "s3cret")

	// 1) 配了正确代理：请求经 SOCKS5 到达本地站点，且携带正确用户名。
	c, err := New(Config{
		BaseURL: site.URL, Cookie: "auth_session=test", TrustEnv: false,
		ProxyURL: "socks5h://avm-acc1:s3cret@" + addr, ProbeTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("New with valid proxy: %v", err)
	}
	credits, err := c.GetCredits(context.Background())
	if err != nil || credits != 123 {
		t.Fatalf("GetCredits via proxy = (%d, %v), want (123, nil)", credits, err)
	}
	mu.Lock()
	if len(*seen) == 0 {
		t.Fatal("proxy server never saw a connection: traffic leaked direct")
	}
	if (*seen)[0].username != "avm-acc1" {
		t.Errorf("proxy username = %q, want avm-acc1", (*seen)[0].username)
	}
	mu.Unlock()
	if siteHits.Load() == 0 {
		t.Error("site behind proxy was never reached")
	}

	// 2) 配了代理但口令错误：必须报错，且请求**绝不能**绕过代理直连到站点。
	before := siteHits.Load()
	badAuth, err := New(Config{
		BaseURL: site.URL, Cookie: "auth_session=test", TrustEnv: false,
		ProxyURL: "socks5h://avm-acc1:wrong@" + addr, ProbeTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatalf("New with bad-auth proxy URL syntax is still valid: %v", err)
	}
	if _, err := badAuth.GetCredits(context.Background()); err == nil {
		t.Fatal("wrong proxy password must fail, never fall back to direct")
	}
	if siteHits.Load() != before {
		t.Error("request reached upstream directly after proxy auth failure (fail-open leak!)")
	}

	// 3) 代理端口不通：同样绝不直连站点。
	dead, err := New(Config{
		BaseURL: site.URL, Cookie: "auth_session=test", TrustEnv: false,
		ProxyURL: "socks5h://127.0.0.1:1", ProbeTimeout: time.Second,
	})
	if err != nil {
		t.Fatalf("New with closed proxy port: %v", err)
	}
	if _, err := dead.GetCredits(context.Background()); err == nil {
		t.Fatal("unreachable proxy must fail closed")
	}
	if siteHits.Load() != before {
		t.Error("request bypassed dead proxy and hit upstream directly")
	}

	// 4) 非法代理 URL：New 阶段直接拒绝。
	if _, err := New(Config{BaseURL: site.URL, ProxyURL: "ftp://127.0.0.1:21"}); err == nil {
		t.Error("unsupported proxy scheme must fail at New()")
	}
}

// TestNewHTTPClientHonorsProxyPrecedence 验证 ProxyURL 优先于 HTTP_PROXY 环境变量。
func TestNewHTTPClientHonorsProxyPrecedence(t *testing.T) {
	var directHits atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`[{"result":{"data":{"json":{"totalRemaining":7}}}}]`))
	}))
	defer site.Close()

	addr, _, _ := startLoopbackSocks5(t, "u", "p")
	// 环境里故意塞一个不可达的 HTTP_PROXY：若代码错用 TrustEnv 而非 ProxyURL 就会失败。
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")

	c, err := New(Config{
		BaseURL: site.URL, Cookie: "auth_session=test", TrustEnv: true,
		ProxyURL: fmt.Sprintf("socks5://u:p@%s", addr), ProbeTimeout: 3 * time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.GetCredits(context.Background()); err != nil {
		t.Fatalf("ProxyURL should win over HTTP_PROXY env: %v", err)
	}
	if directHits.Load() != 1 {
		t.Fatalf("site hits = %d, want 1", directHits.Load())
	}
	pu, perr := c.http.Transport.(*http.Transport).Proxy(&http.Request{})
	if perr != nil || pu == nil || !strings.Contains(pu.String(), addr) {
		t.Errorf("transport.Proxy should point at account proxy, got (%v, %v)", pu, perr)
	}
}
