// Package upstream 是 aivideomaker 网页端内部接口的客户端与提交闸门。
//
// 上游只有一条：**tRPC over `/api`，会话 cookie 认证**。
//
//	GET  /api/{procedure}?batch=1&input={"0":{"json":<input>}}
//	POST /api/{procedure}?batch=1&input=…   body: {"0":{"json":<input>}}
//
// 注意路径**没有 /trpc 前缀**，procedure 直接拼在 `/api` 之后（如 `/api/auth.user`）。
//
// 这条线有三个必须写进代码的事实：
//
//  1. **没有取消端点。** 任务一旦提交，只能删本地记录，上游照跑照扣。
//  2. **并发按账号额度**（premium 2 / pro 4），槽位从创建一直占到任务进入终态 ——
//     不是"创建请求返回就释放"。
//  3. **没有幂等键。** POST 重发一次就可能建出两个任务，而建任务就是计费动作
//     ⇒ "能不能重试"必须按"上游到底有没有接单"来判，不能用"失败就再试一次"。
//
// 所以本包把"提交"拆成三件事：闸门（Queue）、单次提交（createOnce）、
// 幂等安全边界内的重试（Create）。三者分开才能各自被测试钉住。
package upstream

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rsfree/aivideomaker2api/internal/apierr"
)

// 站点约定。
const (
	Page             = "/zh/ai-video-generator"
	ListPage         = "/zh/generations"
	DefaultVisitorID = "f29ee26edcb4e8b96ee17e277a384f6f"
	// CreateProcedure 是建任务 procedure 的**默认值 / 回落目标**。
	// 它是唯一已实测存在的生成 procedure（三次真实提交的成片 URL 里一律是 minimax_h3）。
	// 有渠道配置时由 slots.ResolveModel 解析出的槽位覆盖（见 createOnce）。
	CreateProcedure = "ai.minimaxH3"
	UserAgent       = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 " +
		"(KHTML, like Gecko) Chrome/152.0.0.0 Safari/537.36"
)

// voidInput 是 tRPC 的"无参数"编码：null + meta 标记 undefined。
var voidInput = map[string]any{"0": map[string]any{
	"json": nil,
	"meta": map[string]any{"values": []any{"undefined"}, "v": 1},
}}

// Config 是一个账号的上游客户端配置。
type Config struct {
	BaseURL   string
	Cookie    string
	UserID    string
	VisitorID string

	Timeout      time.Duration
	ProbeTimeout time.Duration
	TrustEnv     bool

	// ProxyURL 是这个账号专用的出口代理（http/https/socks5/socks5h）。
	// 优先级：ProxyURL > TrustEnv（HTTP_PROXY 环境变量）> 直连。
	// 只要填了就必须走它：代理连不上就返回错误，**绝不回退直连**暴露宿主机 IP。
	ProxyURL string

	SubmitRetries      int
	SubmitRetryBackoff time.Duration
	MediaRetries       int
	MediaFetchTimeout  time.Duration
	// MediaHedgeDelay 是对冲延迟：主请求过了这么久还没收到响应头，就并行发一个
	// 备用请求（独立 HTTP/1.1 新连接）。默认 2s —— 正常下载的响应头远小于它，
	// 而卡死的连接会一直不动，等到 media_fetch_timeout（30s）太久了。
	MediaHedgeDelay time.Duration
	CaptchaProbeTTL time.Duration

	// MediaCache 是**跨账号共享**的参考文件缓存（见 mediacache.go）；nil = 不缓存。
	// 指针语义：pool 每号复制一份 Config，但共享同一个缓存实例。
	MediaCache *MediaCache

	Minter *Minter

	// Logf 是可选的日志钩子（账号名由调用方在包装里带上）。
	Logf func(format string, args ...any)
}

func (c Config) withDefaults() Config {
	if c.BaseURL == "" {
		c.BaseURL = "https://aivideomaker.ai"
	}
	if c.VisitorID == "" {
		c.VisitorID = DefaultVisitorID
	}
	if c.Timeout <= 0 {
		c.Timeout = 120 * time.Second
	}
	if c.ProbeTimeout <= 0 {
		c.ProbeTimeout = 8 * time.Second
	}
	if c.SubmitRetryBackoff < 0 {
		c.SubmitRetryBackoff = 0
	}
	if c.MediaFetchTimeout <= 0 {
		c.MediaFetchTimeout = 30 * time.Second
	}
	if c.MediaHedgeDelay <= 0 {
		c.MediaHedgeDelay = 2 * time.Second
	}
	return c
}

// ParseProxyURL 解析并校验账号级出口代理地址。
//
// 支持 http / https / socks5 / socks5h；空串返回 (nil, nil) 表示不指定代理。
// socks5h 归一化成 socks5：Go 标准库的 SOCKS5 拨号器本身就把域名交给代理解析，
// 而 http.Transport 对 socks5 scheme 的支持最成熟（不依赖外部包）。
func ParseProxyURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("代理 URL 解析失败: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	case "socks5", "socks5h":
		u.Scheme = "socks5"
	default:
		return nil, fmt.Errorf("不支持的代理协议 %q（仅支持 http/https/socks5/socks5h）", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("代理 URL 缺少主机地址")
	}
	return u, nil
}

// newHTTPClient 建一个独立连接池的客户端。
//
// 每账号一个 Transport 是刻意的：账号隔离不只是凭据隔离，还包括连接池与限速影响面
// —— 一个账号的上游抖动不应该把别人的连接占满。
func newHTTPClient(cfg Config) (*http.Client, error) {
	transport := &http.Transport{
		Proxy:                 nil, // trust_env=false 时必须真的不走代理（回环实测会被 HTTP_PROXY 拐走）
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	if strings.TrimSpace(cfg.ProxyURL) != "" {
		// fail-closed：配了代理就绝不静默回退直连（那会把账号流量打回宿主机真实 IP）。
		u, err := ParseProxyURL(cfg.ProxyURL)
		if err != nil {
			return nil, err
		}
		transport.Proxy = http.ProxyURL(u)
	} else if cfg.TrustEnv {
		transport.Proxy = http.ProxyFromEnvironment
	}
	return &http.Client{Transport: transport, Timeout: cfg.Timeout}, nil
}

// probeClient 是**只读探测**用的短超时客户端（出口代理的 TLS 握手实测抖到 10s+，
// 一发卡住的探测会把重试循环占满一整个默认超时）。
func newProbeClient(cfg Config, parent *http.Client) *http.Client {
	transport, _ := parent.Transport.(*http.Transport)
	clone := transport.Clone()
	return &http.Client{Transport: clone, Timeout: cfg.ProbeTimeout}
}

// newMediaFallbackClient 是参考文件下载失败后的备用客户端。
//
// 关键不是“再要一个 client”，而是**换一个连接池并禁用 HTTP/2**：复用原连接池重试，
// 可能连续命中同一条已经卡死的 HTTP/2 流/连接。备用 transport 关闭 keep-alive，确保每次
// 重试都是全新的 TCP + TLS 连接；GET 参考文件是幂等操作，这样做不会产生副作用。
func newMediaFallbackClient(parent *http.Client) *http.Client {
	if parent == nil {
		return nil
	}
	transport, ok := parent.Transport.(*http.Transport)
	if !ok || transport == nil {
		return parent
	}
	// 不能只用 Transport.Clone：新版 Go 还会复制内部 Protocols/TLSNextProto，
	// 随后再置 ForceAttemptHTTP2=false 仍可能继续协商 h2。这里显式重建最小 transport，
	// 保证重试连接**只走 HTTP/1.1**，同时沿用原客户端的代理、拨号与 TLS 配置。
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
	if transport.TLSClientConfig != nil {
		tlsConfig = transport.TLSClientConfig.Clone()
	}
	tlsConfig.NextProtos = []string{"http/1.1"}
	clone := &http.Transport{
		Proxy:                  transport.Proxy,
		DialContext:            transport.DialContext,
		TLSClientConfig:        tlsConfig,
		TLSHandshakeTimeout:    transport.TLSHandshakeTimeout,
		ExpectContinueTimeout:  transport.ExpectContinueTimeout,
		ResponseHeaderTimeout:  transport.ResponseHeaderTimeout,
		MaxIdleConns:           transport.MaxIdleConns,
		MaxIdleConnsPerHost:    transport.MaxIdleConnsPerHost,
		IdleConnTimeout:        transport.IdleConnTimeout,
		MaxResponseHeaderBytes: transport.MaxResponseHeaderBytes,
		DisableKeepAlives:      true,
	}
	if clone.DialContext != nil {
		// 备用客户端每次连接都是新建（DisableKeepAlives）⇒ 正好可以按连接序号轮转
		// 解析地址，让对冲/重试分散到不同的 anycast 边缘节点（见 rotatingDialer）。
		clone.DialContext = rotatingDialer(clone.DialContext, nil)
	}
	return &http.Client{Transport: clone, Timeout: parent.Timeout}
}

// rotatingDialer 给"多地址 anycast 域名"的每次新建连接**换一个起点**。
//
// 为什么：参考图域名走腾讯 EdgeOne 的 anycast，DNS 解析出多个边缘地址；Go 默认拨号器
// 每次都从排序后的第一个地址开始 —— 若那个地址对应的边缘正在抽风（回源超时 522），
// 重试多少次、对冲多少路都撞在同一处。这里第 N 次连接从第 N 个地址起轮转，
// 连接失败再顺序试其余地址（与默认拨号器的行为一致）。
//
// lookup 可注入（测试用）；nil = net.DefaultResolver.LookupIPAddr。
func rotatingDialer(dial func(ctx context.Context, network, addr string) (net.Conn, error),
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error)) func(ctx context.Context, network, addr string) (net.Conn, error) {

	var counter atomic.Uint32
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return dial(ctx, network, addr)
		}
		if ip := net.ParseIP(host); ip != nil {
			return dial(ctx, network, addr)
		}
		addrs, lerr := lookup(ctx, host)
		if lerr != nil || len(addrs) <= 1 {
			return dial(ctx, network, addr)
		}
		start := int(counter.Add(1)-1) % len(addrs)
		var lastErr error
		for i := 0; i < len(addrs); i++ {
			ip := addrs[(start+i)%len(addrs)]
			conn, derr := dial(ctx, network, net.JoinHostPort(ip.IP.String(), port))
			if derr == nil {
				return conn, nil
			}
			lastErr = derr
		}
		return nil, lastErr
	}
}

// ParamError / UpstreamError 是错误边界的别名，便于本包内部直接构造。
type ParamError = apierr.ParamError

// UpstreamError 是上游错误。
type UpstreamError = apierr.UpstreamError

// safeResendTransports 是**能证明请求一个字节都没发出去**的传输错误 ⇒ 写请求唯一允许
// 重发的传输错误。
//
// 反例（刻意不在表里）：
//   - ReadTimeout       请求已送达，上游可能已经建好任务，只是响应慢了；
//   - WriteTimeout      请求体写到一半，上游可能已按完整请求处理；
//   - 对端已开始回应后断开。
//
// 这三种正是生产日志里最常见的，**只能靠加超时减少**，不能重试。
var safeResendTransports = map[string]bool{
	"ConnectError": true, "ConnectTimeout": true, "PoolTimeout": true,
	"ProxyError": true, "LocalProtocolError": true, "DialError": true,
}
