package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/rsfree/aivideomaker2api/internal/apierr"
	"github.com/rsfree/aivideomaker2api/internal/debughist"
	"github.com/rsfree/aivideomaker2api/internal/jsonx"
	"github.com/rsfree/aivideomaker2api/internal/pool"
	"github.com/rsfree/aivideomaker2api/internal/store"
	"github.com/rsfree/aivideomaker2api/internal/translate"
	"github.com/rsfree/aivideomaker2api/internal/upstream"
)

// contentRejectionQuotes 是内容审核的**上游原话**（随响应透传）。
//
// 🔴 只透传这**两句话**，不透传整个错误串：后者形如 `ai.minimaxH3: Prompt or Image
// Sensitive`，前缀是站点内部 procedure 名（= 模型路由细节），属于脱敏纪律要挡掉的东西。
// 键是**小写匹配子串**，值是对外原话（保留上游的大小写与措辞）。
var contentRejectionQuotes = []struct{ marker, quote string }{
	{"prompt or image sensitive", "Prompt or Image Sensitive"},
	{"flagged by a content checker",
		"The content could not be processed because it contained material flagged by a content checker."},
}

// submitAsync 把推进（转存 → 抢槽位 → create）压到后台，POST 立即返回 id。
//
// 名额用**信号量**而不是无界 goroutine：推进线程绝大部分时间阻塞在账号闸门上，不产生额外
// 上游流量 ⇒ 名额偏小不会"少打上游"，只会让上游槽位空转。超额时 goroutine 在信号量上排队，
// **对调用方无感**（id 早已返回，状态仍是 queued）。
func (s *Server) submitAsync(entry *store.Entry, plan *translate.Plan) {
	go func() {
		s.submitSem <- struct{}{}
		defer func() { <-s.submitSem }()
		s.submit(entry, plan)
	}()
}

// submit 执行一次完整的提交。**任何失败都写回记录**（对外表现为轮询到的 failed），
// 而不是让调用方在 POST 上等一个可能几百秒的错误。
func (s *Server) submit(entry *store.Entry, plan *translate.Plan) {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.SubmitLease)
	defer cancel()

	// 🔴 默认走**网页会话**：它才有免费档（480p/720p + tier=turbo + ≤10s）。
	//
	// 官方 REST **全程收费**（实测引号：720p/5s=15 分、1080p/5s=20 分、wan30 5s=75 分）。
	// 之前这里写成"非 480p 就走官方"，是拿 `quote.billable=false` 当成了免费依据 ——
	// 那个字段在 schema 里是 `const: false`，恒定值，纯误导。默认切官方 = 替调用方花钱。
	//
	// 要官方通路必须**显式**：`extra_body.aivideomaker_channel="official"`。
	// 路由：**默认网页**（它才有免费档）；官方只在调用方显式点名时使用。
	// 哪些模型该走哪条路，由 `GET /v1/models` 列出来，调用时自己选。
	//
	// 🔴 这里是 free-only 的**最后一道闸**：翻译层已经把付费开关抹掉了，但账本里的
	// 在途任务（升级前落盘的 official WebParams）仍会走到这条分支 —— 重试、重启补推
	// 都会重新经过 submit。只靠 Create 拦截会留下一个"老任务继续花钱"的窗口。
	if s.cfg.FreeOnly && strings.EqualFold(jsonx.String(plan.WebParams["channel"]), "official") {
		s.markFailed(entry.ID, apierr.Param(
			"free-only deployment: the official REST line is disabled (this task predates the policy "+
				"change and was not submitted)", ""))
		return
	}
	if strings.EqualFold(jsonx.String(plan.WebParams["channel"]), "official") {
		if s.official == nil {
			// 明确报错，别默默退回网页 —— 有些模型网页端根本没有，退回去只会换一个更难懂的错。
			s.markFailed(entry.ID, apierr.Param(
				"this model is only available on the official REST API, but no official api key is configured "+
					"(set official.api_key / AVM_OFFICIAL_API_KEY)", "model"))
			return
		}
		s.submitOfficial(ctx, entry, plan)
		return
	}

	// 额度耗尽可以在**本次请求内**换号重试：这类错误明确没接单（空 taskId / 429），
	// 重试零副作用；而池里通常还有别的号。上限 3 次，避免把整池号在一条请求里跑穿。
	const maxQuotaSwitches = 3

	// 网络类失败的重试计数器。单独计数而不是复用 attempt：两类错误混在一个额度里，
	// 一次网络抖动就会挤掉本该给"额度耗尽换号"的机会。
	transports, timeouts := 0, 0

	// 素材只转存一次：上传目标是站点 CDN（全局可读），换号不需要重传。
	// 若上游后续证明 CDN 链接是账号级的，这里要改成"每次换号重传"。
	//
	// 运行期重试走的是同一条路：WebParams 已在首次提交时落盘（含转存后的 CDN 地址），
	// 这里直接复用 —— 重传一次既慢，又会给同一份素材在站点侧多存一份。
	params := plan.WebParams
	rehosted := entry.Rehosted && len(entry.WebParams) > 0
	if rehosted {
		params = entry.WebParams
	}
	// quotaNotes 收集换号过程中的**真实原因**。最后那次失败往往是
	// "all enabled accounts are cooling down"—— 那是结果，不是原因；
	// 不把前面的原因带上，面板上就只剩一句无用的结论（生产截图暴露）。
	var quotaNotes []string
	// withQuotaCause 把换号过程中的原因挂到最终错误上（%w 保留原链，对外码不变）。
	withQuotaCause := func(err error) error {
		if len(quotaNotes) == 0 {
			return err
		}
		return fmt.Errorf("%w — quota exhausted on %s", err, strings.Join(quotaNotes, "; "))
	}

	for attempt := 0; ; attempt++ {
		account, err := s.pool.Acquire(ctx)
		if err != nil {
			s.markFailed(entry.ID, withQuotaCause(err))
			return
		}
		// 账号在**占槽成功之后**立刻写回记录：提交失败时面板与日志里也能看出是哪个号试过。
		// （只在成功时记录会让"失败了但不知道用的哪个号"变成排障死胡同。）
		if _, patchErr := s.store.Patch(entry.ID, func(e *store.Entry) { e.Account = account.Name }); patchErr != nil {
			s.log.Warn("persist account binding failed", "task", entry.ID, "err", patchErr)
		}

		released := false
		release := func() {
			if !released {
				released = true
				account.Queue.Release()
			}
		}

		// 素材必须转存到**站点自己的 CDN**：外链会按 Content-Type 白名单被拒
		//（实测过一个 .jpg 外链返回非标准 MIME image/jpg，字节其实是 PNG）。
		if !rehosted {
			uploaded, upErr := s.rehost(ctx, account, plan.WebParams)
			if upErr != nil {
				release()
				// 以前这里只落盘不写日志也不上报池：封禁号会一直留在调度里反复接活，
				// 每条撞上的任务直接判死（2026-12-31 / 2027-01-01 两批封号实锤暴露）。
				// 转存只是传素材到站点 CDN，不建生成任务也不计费 ⇒ 换号重传是安全幂等的。
				s.pool.ReportFailure(account.Name, upErr)
				if attempt < maxQuotaSwitches && ctx.Err() == nil &&
					(upstream.IsAccountBanned(upErr) || upstream.IsQuotaExhausted(upErr) ||
						upstream.IsQueueFull(upErr) || upstream.IsTransportFailure(upErr)) {
					quotaNotes = append(quotaNotes, fmt.Sprintf("%s: rehost %v", account.Name, upErr))
					s.recordSubmitFailure(entry, "rehost", "web", upErr.Error())
					s.log.Warn("rehost failed, switching account",
						"task", entry.ID, "account", account.Name, "attempt", attempt+1, "err", upErr)
					continue
				}
				s.log.Warn("rehost failed", "task", entry.ID, "account", account.Name, "err", upErr)
				s.markFailed(entry.ID, upErr)
				return
			}
			params = uploaded
			rehosted = true
		}

		// 额度记在 **visitorId** 上，不是记在账号上（实测：同一账号同一时刻，
		// 换一个 32 位 hex 就能建出任务，用共享默认值则 429 FREE_DAILY_LIMIT）。
		// 所以撞额度时先换设备标识再试 —— 号是稀缺的、标识是廉价的。
		// 上限 2 次：够绕过"这个标识被压死"，又不至于把额度池在一条请求里搅穿。
		const visitorRotations = 2
		var taskID string
		var createErr error
		for rot := 0; ; rot++ {
			taskID, createErr = account.Client.Create(ctx, params, plan.CaptchaToken)
			if createErr == nil {
				break
			}
			if !upstream.IsQuotaExhausted(createErr) || rot >= visitorRotations || ctx.Err() != nil {
				break
			}
			id, rotErr := s.pool.RotateVisitorID(account.Name)
			if rotErr != nil {
				break
			}
			s.log.Warn("quota exhausted, rotated visitor id",
				"task", entry.ID, "account", account.Name, "visitor_id", id, "rotation", rot+1)
		}
		if err := createErr; err != nil {
			release()
			s.pool.ReportFailure(account.Name, err)

			// ① 连接层失败（拒绝连接 / DNS / 握手）：请求**明确没送达**，上游不可能
			// 已经建任务 ⇒ 退避 + 换号重试是最安全的一类。
			if upstream.IsTransportFailure(err) && transports < s.cfg.TransportRetries && ctx.Err() == nil {
				transports++
				backoff := retryBackoff(transports, s.cfg.SubmitRetryBackoff)
				s.recordSubmitFailure(entry, "submit", "web", err.Error())
				s.log.Warn("transport failure, backing off then retrying",
					"task", entry.ID, "account", account.Name,
					"attempt", transports, "backoff", backoff.String(), "err", err)
				if !sleepCtx(ctx, backoff) {
					s.markFailed(entry.ID, withQuotaCause(err))
					return
				}
				quotaNotes = append(quotaNotes, fmt.Sprintf("%s: %v", account.Name, err))
				continue
			}

			// ② 读超时（请求已发出、没等到响应）：上游**可能已经建了任务**。
			// 默认不重试（cfg.TimeoutRetries=0）；显式开启时如实标注"可能重复"。
			if upstream.IsSubmitTimeout(err) && timeouts < s.cfg.TimeoutRetries && ctx.Err() == nil {
				timeouts++
				backoff := retryBackoff(timeouts, s.cfg.SubmitRetryBackoff)
				s.recordSubmitFailure(entry, "submit", "web", err.Error())
				s.log.Warn("submit timed out; the upstream may have created a task — retrying anyway (a duplicate is possible)",
					"task", entry.ID, "account", account.Name,
					"attempt", timeouts, "backoff", backoff.String(), "err", err)
				if !sleepCtx(ctx, backoff) {
					s.markFailed(entry.ID, withQuotaCause(err))
					return
				}
				quotaNotes = append(quotaNotes, fmt.Sprintf("%s: %v", account.Name, err))
				continue
			}

			// 并发槽位满：上游回 500 + "The queue is full. The pro plan can only run 4
			// task at a time."。槽位一空就自愈，且明确没接单 ⇒ 换号重试零副作用。
			if upstream.IsQueueFull(err) && attempt < maxQuotaSwitches && ctx.Err() == nil {
				quotaNotes = append(quotaNotes, fmt.Sprintf("%s: %v", account.Name, err))
				s.recordSubmitFailure(entry, "submit", "web", err.Error())
				s.log.Warn("queue full, switching account",
					"task", entry.ID, "account", account.Name, "attempt", attempt+1)
				continue
			}

			// 额度耗尽或账号被封：该号已分别被池打上长冷却或自动停用。
			// 本次请求换下一个号再试 —— 调用方看不到这个中间态。
			// 其余错误保持"一次就失败"：宁可少救，不可多扣（超时可能已建任务）。
			if (upstream.IsQuotaExhausted(err) || upstream.IsAccountBanned(err)) &&
				attempt < maxQuotaSwitches && ctx.Err() == nil {
				quotaNotes = append(quotaNotes, fmt.Sprintf("%s: %v", account.Name, err))
				s.recordSubmitFailure(entry, "submit", "web", err.Error())
				s.log.Warn("quota exhausted, switching account",
					"task", entry.ID, "account", account.Name, "attempt", attempt+1, "err", err)
				continue
			}

			// 最终失败：把之前每次撞墙的原因串进错误（%w 保留原链，对外码不变）。
			s.markFailed(entry.ID, withQuotaCause(err))
			s.recordSubmitFailure(entry, "submit", "web", err.Error())
			s.log.Warn("submit failed", "task", entry.ID, "account", account.Name, "err", err)
			return
		}
		s.pool.ReportSuccess(account.Name)

		if _, err := s.store.Patch(entry.ID, func(e *store.Entry) {
			e.TaskID = taskID
			e.Account = account.Name
			e.SubmittedAtMs = time.Now().UnixMilli()
			e.Status = "queued"
			// 落盘"实际发出去的参数"：运行期失败要能原样重提，素材不必再转存。
			e.WebParams = params
			e.Rehosted = rehosted
		}); err != nil {
			s.log.Error("persist upstream task id failed", "task", entry.ID, "err", err)
		}

		// 槽位由盯梢 goroutine 在**终态**释放 —— 上游的槽位语义就是"跑到出片"。
		account.Queue.Watch(taskID)
		s.log.Info("submitted", "task", entry.ID, "upstream_task", taskID, "account", account.Name)

		// 账本：公网 API 跑的单也要进历史（面板只记调试页那些动作，缺了这半边就不叫账本）。
		s.recordSubmit(entry, plan, "web", taskID, nil)
		return
	}
}

// markFailed 把一条记录转成终态失败，并写下**可区分的**失败事实。
//
// 写三个键：
//   - `SubmitErrorCode`  —— 对外码：审核 = ContentFiltered，闸门 = RateLimitExceeded，
//     其余 = SubmissionFailed（保持原值 ⇒ 老调用方零感知）。
//   - `SubmitErrorQuote` —— 仅审核时非空 = **上游原话**。
//   - `SubmitError`      —— 内部归因全文，只进日志与面板，**不进对外响应体**。
//
// 只有一个对外码会让下游无法判断"该不该重试"（生产实测：59 条审核失败里有 34 次是
// 调用方盲目重发，把失败率从 6.6% 抬到 15.7%）。ContentFiltered 就是那个"别再试了"的信号。
func (s *Server) markFailed(entryID string, err error) {
	code := codeSubmitFailed
	quote := ""
	hint := ""
	// 池里没有可用账号（全部冷却/停用）本质也是"限流"：调用方该等，不该改参数。
	var noAccount *pool.ErrNoAccount
	if errors.As(err, &noAccount) {
		code = codeRateLimited
		// 与 submit_error 不重复：那里已经写清"谁在冷却、为什么"，这里只给动作。
		hint = "wait for the cooldown shown in the panel, or enable more accounts in the pool"
	}
	var upErr *apierr.UpstreamError
	if errors.As(err, &upErr) {
		if upstream.IsContentRejection(upErr) {
			code = codeContentFiltered
			quote = quoteForContentRejection(upErr)
		} else if upErr.Code == "CAPTCHA_REQUIRED" || upstream.IsQuotaExhausted(upErr) || upstream.IsQueueFull(upErr) {
			// 额度耗尽同样是"换个时间/换个号再来"，不是参数错。
			code = codeRateLimited
		}
		// 已脱敏的对外说法：让"轮询到的失败"可操作（等闸门 / 换素材 / 加余额），
		// 而不是一句"提交失败"。它是**我们的话**，与 quote（上游原话）分开存。
		hint = clientMessage(upErr)
	}
	_, patchErr := s.store.Patch(entryID, func(e *store.Entry) {
		e.Status = "failed"
		e.SubmitErrorCode = code
		e.SubmitErrorQuote = quote
		e.SubmitErrorHint = hint
		e.SubmitError = err.Error()
	})
	if patchErr != nil {
		s.log.Error("persist submit failure failed", "task", entryID, "err", patchErr)
	}
	s.cache.drop(entryID)
}

func quoteForContentRejection(err *apierr.UpstreamError) string {
	blob := strings.ToLower(err.Error())
	for _, c := range contentRejectionQuotes {
		if strings.Contains(blob, c.marker) {
			return c.quote
		}
	}
	return ""
}

// ---------------------------------------------------------------- rehost --

type rehostJob struct {
	key   string // `imageUrl` / `referenceImageUrls[0]` …
	value string
	index int // >=0 表示数组元素
	base  string
}

// rehost 把外链 / 内联 data URI 媒体转存到站点 CDN，返回**新**的 params。
//
// ⚠️ 并行执行（项数上限 7，互为独立）：串行时总耗时 = 各项之和（3 张图各 3s ⇒ 9s），
// 并行后 ≈ 最慢一项。预算语义不变（任一项发现超预算就抛 504，**点名**是哪一步哪一项）；
// 失败语义不变：任一项失败 ⇒ 整次创建失败。
func (s *Server) rehost(ctx context.Context, account *pool.Account, params map[string]any) (map[string]any, error) {
	out := make(map[string]any, len(params))
	for k, v := range params {
		out[k] = v
	}

	var jobs []rehostJob
	for _, key := range []string{"imageUrl", "lastFrameUrl", "referenceVideoUrl"} {
		if value := jsonx.String(out[key]); value != "" {
			jobs = append(jobs, rehostJob{key: key, value: value, index: -1})
		}
	}
	for _, key := range []string{"referenceImageUrls", "referenceAudioUrls"} {
		values := jsonx.Slice(out[key])
		if values == nil {
			if typed, ok := out[key].([]string); ok {
				for i, v := range typed {
					if strings.TrimSpace(v) != "" {
						jobs = append(jobs, rehostJob{key: key, value: v, index: i})
					}
				}
			}
			continue
		}
		for i, raw := range values {
			if v := jsonx.String(raw); v != "" {
				jobs = append(jobs, rehostJob{key: key, value: v, index: i})
			}
		}
	}
	if len(jobs) == 0 {
		return out, nil // 纯文生视频：连 worker 都不必起
	}

	budget := upstream.NewBudget(s.cfg.MediaRehostBudget)
	type result struct {
		job       rehostJob
		publicURL string
		err       error
	}
	results := make([]result, len(jobs))
	sem := make(chan struct{}, minInt(s.cfg.RehostWorkers, len(jobs)))
	var wg sync.WaitGroup
	for i, job := range jobs {
		wg.Add(1)
		go func(i int, job rehostJob) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			publicURL, err := s.uploadOne(ctx, account, job.value, budget)
			results[i] = result{job: job, publicURL: publicURL, err: err}
		}(i, job)
	}
	wg.Wait()

	// 按提交顺序回收 ⇒ 第一个错误就是"第一项"的错误，与串行时代一致。
	for _, res := range results {
		if res.err != nil {
			return nil, res.err
		}
		if res.job.index >= 0 {
			values := jsonx.Slice(out[res.job.key])
			if values == nil {
				if typed, ok := out[res.job.key].([]string); ok {
					typed[res.job.index] = res.publicURL
					out[res.job.key] = typed
					continue
				}
				continue
			}
			values[res.job.index] = res.publicURL
			out[res.job.key] = values
			continue
		}
		out[res.job.key] = res.publicURL
	}
	return out, nil
}

// uploadOne 处理**单个**媒体值。
//
// 已经是站点 CDN 的地址原样放过，不重复上传 —— 那既浪费一次上传，也会让同一份素材
// 在站点侧多存一份。
func (s *Server) uploadOne(ctx context.Context, account *pool.Account, value string,
	budget *upstream.Budget) (string, error) {
	if isSiteCDN(value) {
		return value, nil
	}
	if strings.HasPrefix(value, "data:") {
		buf, mime, err := decodeDataURI(value)
		if err != nil {
			// 解不开的 data URI 原样透传，让上游给出更明确的报错（不猜）。
			return value, nil
		}
		_ = mime
		upload, err := account.Client.UploadBytes(ctx, buf, "inline", false, budget)
		if err != nil {
			return "", err
		}
		if upload.PublicURL == "" {
			return "", apierr.NewUpstream("uploads.getPresignedUrl", "upstream returned no publicUrl", "", 0)
		}
		return upload.PublicURL, nil
	}
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		upload, err := account.Client.UploadURL(ctx, value, false, budget)
		if err != nil {
			return "", err
		}
		if upload.PublicURL == "" {
			return "", apierr.NewUpstream("uploads.getPresignedUrl", "upstream returned no publicUrl", "", 0)
		}
		return upload.PublicURL, nil
	}
	return value, nil
}

func isSiteCDN(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return host == "img2video.ai" || strings.HasSuffix(host, ".img2video.ai")
}

func decodeDataURI(value string) ([]byte, string, error) {
	rest := strings.TrimPrefix(value, "data:")
	semi := strings.Index(rest, ";base64,")
	if semi < 0 {
		return nil, "", fmt.Errorf("not a base64 data URI")
	}
	mime := rest[:semi]
	payload := rest[semi+len(";base64,"):]
	buf, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return nil, "", err
	}
	return buf, mime, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// submitOfficial 走官方 REST 下单（`POST /api/v1/generate/{model}`）。
//
// 官方接口是**同步返回**的：一次调用就给出 taskId 与 creditsCharged，
// 不需要"受理即返 + 后台推进"，也就不需要槽位和闸门重试。
func (s *Server) submitOfficial(ctx context.Context, entry *store.Entry, plan *translate.Plan) {
	// 官方模型的 body 由 translate 按模型规格**已经建好**（每个模型的 duration 类型、
	// 分辨率写法都不一样，见 internal/official/models.go）。这里只负责发。
	if pre := jsonx.Map(plan.WebParams["official_body"]); pre != nil {
		model := jsonx.String(plan.WebParams["official_model"])
		if model == "" {
			model = "minimax"
		}
		res, err := s.official.Generate(ctx, model, pre)
		if err != nil {
			s.markFailed(entry.ID, err)
			s.log.Warn("official submit failed", "task", entry.ID, "model", model, "err", err)
			return
		}
		s.persistOfficial(ctx, entry, res, model)
		return
	}

	// 落到这里说明是"显式点名 official 的 minimax"（没有预建 body），按传统字段拼。
	wp := plan.WebParams
	body := map[string]any{
		"content":  jsonx.String(wp["content"]),
		"duration": intOfAny(wp["duration"]),
		"tier":     firstNonEmptyStr(jsonx.String(wp["tier"]), "turbo"),
	}
	if r := jsonx.String(wp["resolution"]); r == "720p" || r == "1080p" {
		body["resolution"] = r
	}
	// 官方的枚举叫 "auto"，站点侧叫 "adaptive"。
	if a := jsonx.String(wp["aspectRatio"]); a != "" {
		if a == "adaptive" || a == "auto" {
			body["aspectRatio"] = "auto"
		} else {
			body["aspectRatio"] = a
		}
	}
	for _, k := range []string{"imageUrl", "lastFrameUrl", "referenceVideoUrl"} {
		if v := jsonx.String(wp[k]); v != "" {
			body[k] = v
		}
	}
	if refs, ok := wp["referenceImageUrls"].([]string); ok && len(refs) > 0 {
		body["referenceImageUrls"] = refs
	}
	if refs, ok := wp["referenceAudioUrls"].([]string); ok && len(refs) > 0 {
		body["referenceAudioUrls"] = refs
	}

	res, err := s.official.Generate(ctx, "minimax", body)
	if err != nil {
		s.markFailed(entry.ID, err)
		s.log.Warn("official submit failed", "task", entry.ID, "err", err)
		return
	}
	s.persistOfficial(ctx, entry, res, "minimax")
}

// persistOfficial 把官方返回的 taskId / 计费落库。两条官方分支共用。
func (s *Server) persistOfficial(ctx context.Context, entry *store.Entry, res map[string]any, model string) {
	taskID := jsonx.String(res["taskId"])
	charged := intOfAny(res["creditsCharged"])

	if _, err := s.store.Patch(entry.ID, func(e *store.Entry) {
		e.TaskID = taskID
		e.Account = "official"
		e.Upstream = "official"
		e.UpstreamModel = model
		e.SubmittedAtMs = time.Now().UnixMilli()
		e.Status = "queued"
		if charged > 0 {
			e.Usage = map[string]any{"paid": true, "credits": charged}
		}
	}); err != nil {
		s.log.Error("persist official task id failed", "task", entry.ID, "err", err)
	}
	s.log.Info("submitted", "task", entry.ID, "upstream_task", taskID,
		"account", "official", "model", model, "credits", charged, "channel", "official")
	s.recordSubmit(entry, nil, "official", taskID, map[string]any{"credits": charged})
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func intOfAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	}
	return 0
}

// recordSubmit 往账本里写一条**真实提交**。
//
// plan 可能为空（官方分支手里只有 entry）——那就退回到 entry 自己的字段，
// 宁可少几个细节，也别因为拿不到 plan 就整条不记。
func (s *Server) recordSubmit(entry *store.Entry, plan *translate.Plan, channel, taskID string, extra map[string]any) {
	if s.history == nil || !s.history.Enabled() {
		return
	}
	model := entry.Model
	billed := false
	if plan != nil {
		if m := jsonx.String(plan.Effective["model"]); m != "" {
			model = m
		}
		billed, _ = plan.Effective["billed"].(bool)
	}
	if v, ok := extra["credits"].(int); ok && v > 0 {
		billed = true
	}
	s.history.Append(debughist.Record{
		Kind: "submit", Model: model, Channel: channel, Billed: billed,
		OK: true, TaskID: entry.ID,
	})
}

// recordSubmitFailure 记一次失败的提交（失败也要留痕，否则"为什么没跑"无从追）。
func (s *Server) recordSubmitFailure(entry *store.Entry, kind, channel, errText string) {
	if s.history == nil || !s.history.Enabled() {
		return
	}
	s.history.Append(debughist.Record{
		Kind: kind, Model: entry.Model, Channel: channel, OK: false, Error: errText, TaskID: entry.ID,
	})
}

// forcedWeb 允许调用方强制留在网页通路（`extra_body.aivideomaker_channel="web"`）。
//
// 存在意义：有人就是要用网页那张账单/那条额度，或者官方 key 想省着用。
// 但**不做默认** —— 默认必须是更稳的那条。
func forcedWeb(plan *translate.Plan) bool {
	if plan == nil || plan.WebParams == nil {
		return false
	}
	return strings.EqualFold(jsonx.String(plan.WebParams["channel"]), "web")
}

// retryBackoff 返回第 n 次重试的退避时长：base、2×base、4×base… 封顶 8s。
//
// 封顶很小是刻意的：这类重试发生在**同步提交路径**上，调用方正等着 POST 返回；
// 退避再长就成了"我们把超时转嫁给调用方"。
func retryBackoff(n int, base time.Duration) time.Duration {
	if base <= 0 {
		base = time.Second
	}
	if n <= 0 {
		return 0
	}
	d := base << (n - 1)
	if max := 8 * time.Second; d > max {
		d = max
	}
	return d
}

// sleepCtx 等待 d，ctx 先结束就返回 false（调用方据此放弃重试，而不是硬等）。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}
