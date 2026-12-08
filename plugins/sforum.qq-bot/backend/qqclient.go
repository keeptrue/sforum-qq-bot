package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// defaultQQBaseURL 是 QQ 开放平台 OpenAPI 的统一基址（取凭证也在同一域名下）。
	defaultQQBaseURL = "https://api.bot.qq.com"

	tokenPath   = "/app/getAppAccessToken"
	gatewayPath = "/gateway"

	// groupPathPrefix 是群侧 RESTful 前缀：群消息、群信息、群成员都挂在
	// /v2/groups/{group_openid}/… 下。
	groupPathPrefix = "/v2/groups/"

	// tokenRefreshMargin 是提前刷新量：平台在过期前 60 秒内取新凭证可新旧并存，
	// 我们提前 300 秒换新，留足时钟偏差与一次重试的余量。
	tokenRefreshMargin = 300 * time.Second
	// tokenFallbackTTL 是平台没给 expires_in 时的保守有效期。
	tokenFallbackTTL = 7200 * time.Second
)

// flexInt 是「平台可能给数字、也可能给字符串」的整型。
//
// 取凭证接口实测返回 {"access_token":"…","expires_in":"7111"}——expires_in 是
// **字符串**，而文档示例与早期版本给的是数字。写成 int 会让 json.Unmarshal 直接
// 报 "cannot unmarshal string into Go struct field … of type int"，token 永远拿不到
// （0.4.0 线上离线就是这么来的）。两种形状都要能读。
//
// 空串、null、缺字段都当 0，由调用方按「0 = 平台没给」处理。
type flexInt int

func (f *flexInt) UnmarshalJSON(raw []byte) error {
	text := strings.TrimSpace(string(raw))
	if text == "" || text == "null" {
		*f = 0
		return nil
	}
	if text[0] == '"' {
		var quoted string
		if err := json.Unmarshal(raw, &quoted); err != nil {
			return errFlexInt
		}
		quoted = strings.TrimSpace(quoted)
		if quoted == "" {
			*f = 0
			return nil
		}
		value, err := strconv.ParseInt(quoted, 10, 64)
		if err != nil {
			return errFlexInt
		}
		*f = flexInt(value)
		return nil
	}
	var numeric float64
	if err := json.Unmarshal(raw, &numeric); err != nil {
		return errFlexInt
	}
	*f = flexInt(int64(numeric))
	return nil
}

// errFlexInt 只说「形状不对」，不回显字段值。
var errFlexInt = errors.New("字段既不是数字也不是整数字符串")

// QQError 是一次 QQ 接口调用的失败。Reason 是给管理员看的中文文案，Code 只放在
// 括号里供排错；Transient 决定调度器是否值得重试。
type QQError struct {
	Code       int
	HTTPStatus int
	Reason     string
	Transient  bool
	Detail     string
}

func (e *QQError) Error() string {
	if e == nil {
		return ""
	}
	message := e.Reason
	if e.Code != 0 {
		message = fmt.Sprintf("%s(err_code %d)", message, e.Code)
	} else if e.HTTPStatus != 0 {
		message = fmt.Sprintf("%s(HTTP %d)", message, e.HTTPStatus)
	}
	if e.Detail != "" {
		message += "：" + e.Detail
	}
	return message
}

// AdminMessage 是可以直接贴给管理员的一句话，不含请求体与凭证。
func (e *QQError) AdminMessage() string {
	if e == nil {
		return ""
	}
	message := e.Reason
	if e.Code != 0 {
		message += fmt.Sprintf("（err_code %d）", e.Code)
	}
	return message
}

// SendResult 是一次成功投递的回执。
type SendResult struct {
	MessageID string
}

// QQClient 负责取凭证与发群消息。它是并发安全的：token 缓存、刷新序列化由内部锁保证。
type QQClient struct {
	appID     string
	appSecret string
	baseURL   string
	http      *http.Client
	timeout   time.Duration
	log       *logger
	now       func() time.Time

	mu          sync.Mutex
	token       string
	tokenExpiry time.Time

	// refreshGate 是容量 1 的信号量：拿到令牌的那个调用方去刷新，其余调用方
	// **可以带着 ctx 等待**。用 channel 而不是 Mutex 是因为「等锁」必须能被预算
	// 取消——groups/list 的 4 秒预算、dispatcher 的发送超时都压在这条路径上。
	refreshGate chan struct{}
}

func newQQClient(config Config, log *logger) *QQClient {
	return &QQClient{
		appID:       config.AppID,
		appSecret:   config.AppSecret,
		baseURL:     defaultQQBaseURL,
		http:        &http.Client{},
		timeout:     config.SendTimeout(),
		log:         log,
		now:         time.Now,
		refreshGate: make(chan struct{}, 1),
	}
}

// configuredBool 报告凭据是否齐全。
func (c *QQClient) configured() bool {
	return c != nil && strings.TrimSpace(c.appID) != "" && strings.TrimSpace(c.appSecret) != ""
}

// AccessToken 返回缓存的访问凭证；临近过期或已过期时重新获取。
func (c *QQClient) AccessToken(ctx context.Context) (string, error) {
	if !c.configured() {
		return "", &QQError{Reason: "尚未配置 AppID / AppSecret"}
	}
	c.mu.Lock()
	cached := c.token
	expiry := c.tokenExpiry
	c.mu.Unlock()
	if cached != "" && c.now().Add(tokenRefreshMargin).Before(expiry) {
		return cached, nil
	}
	return c.refreshToken(ctx)
}

func (c *QQClient) refreshToken(ctx context.Context) (string, error) {
	// 同一个进程里只有一个刷新者；其余调用等它写回缓存后直接命中。
	//
	// 等锁可被 ctx 取消：否则「4 秒预算」在别的调用方正刷新 token 时会失效。
	// 取消只发生在**等锁**阶段，刷新本身没开始，所以不会留下半刷新的缓存状态。
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case c.refreshGate <- struct{}{}:
	case <-ctx.Done():
		return "", &QQError{
			Reason:    "等待刷新访问凭证时已超时",
			Transient: true,
			Detail:    truncateErrorDetail(ctx.Err()),
		}
	}
	defer func() { <-c.refreshGate }()

	c.mu.Lock()
	cached := c.token
	expiry := c.tokenExpiry
	c.mu.Unlock()
	if cached != "" && c.now().Add(tokenRefreshMargin).Before(expiry) {
		return cached, nil
	}

	body, err := json.Marshal(map[string]string{"appId": c.appID, "clientSecret": c.appSecret})
	if err != nil {
		return "", &QQError{Reason: "构造取凭证请求失败"}
	}
	requestCtx, cancel := c.requestContext(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, c.baseURL+tokenPath, bytes.NewReader(body))
	if err != nil {
		return "", &QQError{Reason: "构造取凭证请求失败"}
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := c.http.Do(request)
	if err != nil {
		return "", transportError(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", transportError(err)
	}

	var decoded struct {
		AccessToken string  `json:"access_token"`
		ExpiresIn   flexInt `json:"expires_in"`
		Code        int     `json:"code"`
		Message     string  `json:"message"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		if response.StatusCode >= http.StatusInternalServerError {
			return "", &QQError{HTTPStatus: response.StatusCode, Reason: "连不上 QQ 接口", Transient: true}
		}
		// 两种失败要能分开：body 根本不是 JSON（网关/代理回了 HTML 之类），
		// 还是 JSON 能开但字段形状不对（例如 expires_in 既非数字也非字符串）。
		// 只报状态码、Content-Type 与字节数——body 原文与任何 token 都不进错误。
		if !json.Valid(payload) {
			return "", &QQError{
				HTTPStatus: response.StatusCode,
				Reason: fmt.Sprintf("QQ 取凭证接口返回的不是 JSON（HTTP %d，Content-Type %s，%d 字节）",
					response.StatusCode, response.Header.Get("Content-Type"), len(payload)),
			}
		}
		return "", &QQError{
			HTTPStatus: response.StatusCode,
			Reason:     fmt.Sprintf("QQ 取凭证接口的响应字段形状不对（HTTP %d）", response.StatusCode),
			Detail:     err.Error(),
		}
	}
	// 取凭证接口的业务失败仍是 HTTP 200，必须按 body 的 code 判成败。
	if decoded.Code != 0 {
		return "", errorForCode(decoded.Code, decoded.Message, response.StatusCode)
	}
	if response.StatusCode >= http.StatusInternalServerError {
		return "", &QQError{HTTPStatus: response.StatusCode, Reason: "连不上 QQ 接口", Transient: true}
	}
	if strings.TrimSpace(decoded.AccessToken) == "" {
		return "", &QQError{
			HTTPStatus: response.StatusCode,
			Reason:     fmt.Sprintf("QQ 取凭证接口没有返回 access_token（HTTP %d）", response.StatusCode),
			Detail:     strings.TrimSpace(decoded.Message),
		}
	}

	ttl := tokenFallbackTTL
	if seconds := int(decoded.ExpiresIn); seconds > 0 {
		ttl = time.Duration(seconds) * time.Second
	}
	c.mu.Lock()
	c.token = decoded.AccessToken
	c.tokenExpiry = c.now().Add(ttl)
	c.mu.Unlock()
	return decoded.AccessToken, nil
}

// invalidateToken 丢弃缓存凭证。HTTP 401 之后调用，强制下一次重新取。
func (c *QQClient) invalidateToken() {
	c.mu.Lock()
	c.token = ""
	c.tokenExpiry = time.Time{}
	c.mu.Unlock()
}

// sendOptions 是一次群消息发送的可选参数。
type sendOptions struct {
	// msgID 非空表示**被动回复**：平台在事件发生后的 5 分钟窗口内接受这条消息，
	// 且不占主动消息频控。空值就是主动消息。
	msgID string
}

// SendGroupMessage 向一个群发送文本或 Markdown 消息（主动消息）。HTTP 401 表示
// 凭证失效，这里强制重取一次并重试一次；其余失败由 err_code 分类。
func (c *QQClient) SendGroupMessage(ctx context.Context, groupOpenID, content, format string) (SendResult, error) {
	return c.sendGroupMessage(ctx, groupOpenID, content, format, sendOptions{})
}

// SendPassiveGroupMessage 用 msg_id 回复一条群消息（被动消息）。被动回复不占
// 主动消息频控，是「被 @ 之后回一句」的唯一合规姿势；msg_id 为空时直接失败，
// 不退化成本地主动消息——那会把一次交互变成一条计入日额度的推送。
func (c *QQClient) SendPassiveGroupMessage(ctx context.Context, groupOpenID, msgID, content, format string) (SendResult, error) {
	msgID = strings.TrimSpace(msgID)
	if msgID == "" {
		return SendResult{}, &QQError{Reason: "缺少 msg_id，无法被动回复"}
	}
	return c.sendGroupMessage(ctx, groupOpenID, content, format, sendOptions{msgID: msgID})
}

func (c *QQClient) sendGroupMessage(ctx context.Context, groupOpenID, content, format string, opts sendOptions) (SendResult, error) {
	if !c.configured() {
		return SendResult{}, &QQError{Reason: "尚未配置 AppID / AppSecret"}
	}
	token, err := c.AccessToken(ctx)
	if err != nil {
		return SendResult{}, err
	}
	result, err := c.sendOnce(ctx, token, groupOpenID, content, format, opts)
	var qqError *QQError
	if err == nil || !errors.As(err, &qqError) || qqError.HTTPStatus != http.StatusUnauthorized {
		return result, err
	}
	c.invalidateToken()
	fresh, refreshErr := c.AccessToken(ctx)
	if refreshErr != nil {
		return SendResult{}, refreshErr
	}
	return c.sendOnce(ctx, fresh, groupOpenID, content, format, opts)
}

func (c *QQClient) sendOnce(ctx context.Context, token, groupOpenID, content, format string, opts sendOptions) (SendResult, error) {
	body := map[string]any{"msg_type": 0, "content": content}
	if strings.EqualFold(strings.TrimSpace(format), messageFormatMarkdown) {
		body = map[string]any{"msg_type": 2, "markdown": map[string]string{"content": content}}
	}
	if opts.msgID != "" {
		// 被动回复的唯一开关就是这一个字段：平台按它把消息落进 5 分钟窗口，
		// 并且不计入主动消息频控。
		body["msg_id"] = opts.msgID
		// msg_seq 与 msg_id 联合去重：相同的组合重复发送会失败。我们靠网关侧的
		// 「每群 60 秒只回一次」保证同一个 msg_id 只回一次，所以这里固定写 1——
		// 固定值让平台成为第二道去重防线；改成自增反而会绕开它。
		body["msg_seq"] = 1
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return SendResult{}, &QQError{Reason: "构造消息请求失败"}
	}
	endpoint := c.baseURL + "/v2/groups/" + url.PathEscape(groupOpenID) + "/messages"
	requestCtx, cancel := c.requestContext(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return SendResult{}, &QQError{Reason: "构造消息请求失败"}
	}
	request.Header.Set("Authorization", "QQBot "+token)
	request.Header.Set("Content-Type", "application/json; charset=utf-8")
	response, err := c.http.Do(request)
	if err != nil {
		return SendResult{}, transportError(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return SendResult{}, transportError(err)
	}

	var decoded struct {
		ID      string `json:"id"`
		ErrCode int    `json:"err_code"`
		Message string `json:"message"`
		TraceID string `json:"trace_id"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		if response.StatusCode >= http.StatusInternalServerError {
			return SendResult{}, &QQError{HTTPStatus: response.StatusCode, Reason: "连不上 QQ 接口", Transient: true}
		}
		return SendResult{}, &QQError{HTTPStatus: response.StatusCode, Reason: "QQ 消息接口返回了无法解析的内容"}
	}
	// 成败只认 err_code：平台在 200 里返回业务失败，也在 4xx 里给结构化错误。
	if decoded.ErrCode != 0 {
		qqError := errorForCode(decoded.ErrCode, decoded.Message, response.StatusCode)
		// 平台的原始 message 与 trace_id 都要留下：此前 traceDetail 会无条件
		// 覆写 errorForCode 在 default 分支写好的 Detail，排障时只剩 trace。
		qqError.Detail = joinErrorDetail(qqError.Detail, decoded.Message, traceDetail(decoded.TraceID))
		return SendResult{}, qqError
	}
	if response.StatusCode >= http.StatusInternalServerError {
		return SendResult{}, &QQError{HTTPStatus: response.StatusCode, Reason: "连不上 QQ 接口", Transient: true}
	}
	if response.StatusCode == http.StatusUnauthorized {
		return SendResult{}, &QQError{HTTPStatus: response.StatusCode, Reason: "访问凭证已失效"}
	}
	if response.StatusCode >= http.StatusBadRequest {
		return SendResult{}, &QQError{
			HTTPStatus: response.StatusCode,
			Reason:     "QQ 接口拒绝了本次请求",
			Detail:     traceDetail(decoded.TraceID),
		}
	}
	return SendResult{MessageID: decoded.ID}, nil
}

// GroupName 取群名。`GET /v2/groups/{group_openid}/info` 只对**白名单机器人**
// 开放：普通应用会拿到 err_code 11253，所以调用方必须把失败当成「暂时拿不到
// 名字」，而不是致命错误。
func (c *QQClient) GroupName(ctx context.Context, groupOpenID string) (string, error) {
	if !c.configured() {
		return "", &QQError{Reason: "尚未配置 AppID / AppSecret"}
	}
	groupOpenID = strings.TrimSpace(groupOpenID)
	if groupOpenID == "" {
		return "", &QQError{Reason: "群 OpenID 为空"}
	}
	token, err := c.AccessToken(ctx)
	if err != nil {
		return "", err
	}
	name, err := c.groupNameOnce(ctx, token, groupOpenID)
	var qqError *QQError
	if err == nil || !errors.As(err, &qqError) || qqError.HTTPStatus != http.StatusUnauthorized {
		return name, err
	}
	c.invalidateToken()
	fresh, refreshErr := c.AccessToken(ctx)
	if refreshErr != nil {
		return "", refreshErr
	}
	return c.groupNameOnce(ctx, fresh, groupOpenID)
}

func (c *QQClient) groupNameOnce(ctx context.Context, token, groupOpenID string) (string, error) {
	endpoint := c.baseURL + groupPathPrefix + url.PathEscape(groupOpenID) + "/info"
	requestCtx, cancel := c.requestContext(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", &QQError{Reason: "构造群信息请求失败"}
	}
	request.Header.Set("Authorization", "QQBot "+token)
	response, err := c.http.Do(request)
	if err != nil {
		return "", transportError(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", transportError(err)
	}

	// 群侧接口按 err_code 报业务失败，取凭证与接入点那一族用的是 code。两个都读：
	// 万一平台换字段名，「没有权限」也不会被误当成「没有群名」。
	var decoded struct {
		GroupName string `json:"group_name"`
		ErrCode   int    `json:"err_code"`
		Code      int    `json:"code"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		if response.StatusCode >= http.StatusInternalServerError {
			return "", &QQError{HTTPStatus: response.StatusCode, Reason: "连不上 QQ 接口", Transient: true}
		}
		return "", &QQError{HTTPStatus: response.StatusCode, Reason: "QQ 群信息接口返回了无法解析的内容"}
	}
	if decoded.ErrCode != 0 {
		return "", errorForCode(decoded.ErrCode, decoded.Message, response.StatusCode)
	}
	if decoded.Code != 0 {
		return "", errorForCode(decoded.Code, decoded.Message, response.StatusCode)
	}
	if response.StatusCode >= http.StatusInternalServerError {
		return "", &QQError{HTTPStatus: response.StatusCode, Reason: "连不上 QQ 接口", Transient: true}
	}
	if response.StatusCode == http.StatusUnauthorized {
		return "", &QQError{HTTPStatus: response.StatusCode, Reason: "访问凭证已失效"}
	}
	if response.StatusCode >= http.StatusBadRequest {
		return "", &QQError{HTTPStatus: response.StatusCode, Reason: "QQ 接口拒绝了本次请求"}
	}
	name := strings.TrimSpace(decoded.GroupName)
	if name == "" {
		return "", &QQError{HTTPStatus: response.StatusCode, Reason: "QQ 群信息接口没有返回群名"}
	}
	return name, nil
}

// GatewayURL 取 WebSocket 接入点。
func (c *QQClient) GatewayURL(ctx context.Context) (string, error) {
	if !c.configured() {
		return "", &QQError{Reason: "尚未配置 AppID / AppSecret"}
	}
	token, err := c.AccessToken(ctx)
	if err != nil {
		return "", err
	}
	requestCtx, cancel := c.requestContext(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, c.baseURL+gatewayPath, nil)
	if err != nil {
		return "", &QQError{Reason: "构造接入点请求失败"}
	}
	request.Header.Set("Authorization", "QQBot "+token)
	response, err := c.http.Do(request)
	if err != nil {
		return "", transportError(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", transportError(err)
	}
	var decoded struct {
		URL     string `json:"url"`
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return "", &QQError{HTTPStatus: response.StatusCode, Reason: "QQ 接入点接口返回了无法解析的内容"}
	}
	if decoded.Code != 0 {
		return "", errorForCode(decoded.Code, decoded.Message, response.StatusCode)
	}
	if response.StatusCode >= http.StatusInternalServerError {
		return "", &QQError{HTTPStatus: response.StatusCode, Reason: "连不上 QQ 接口", Transient: true}
	}
	if strings.TrimSpace(decoded.URL) == "" {
		return "", &QQError{HTTPStatus: response.StatusCode, Reason: "QQ 接入点接口没有返回地址"}
	}
	return strings.TrimSpace(decoded.URL), nil
}

// requestContext 给单次请求套上配置的超时。调用方已有截止时间时尊重更紧的那个。
func (c *QQClient) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Deadline(); ok || c.timeout <= 0 {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, c.timeout)
}

// errorForCode 把平台错误码翻译成管理员能读的一句话，并给出是否值得重试。
func errorForCode(code int, message string, httpStatus int) *QQError {
	qqError := &QQError{Code: code, HTTPStatus: httpStatus}
	switch code {
	case 100007, 100016, 10004:
		qqError.Reason = "凭据无效：AppID 或 AppSecret 不正确，或机器人已不存在"
	case 100001:
		qqError.Reason = "取凭据过于频繁，请稍后再试"
		qqError.Transient = true
	case 40034100:
		qqError.Reason = "主动消息已超出频控，请降低推送频率"
		qqError.Transient = true
	case 304022:
		qqError.Reason = "该时段不允许推送"
	case 40034005, 304103:
		// 被动回复用的 msg_id 过期：平台只接受事件发生后 5 分钟内的回复。
		qqError.Reason = "被动回复窗口已过期（msg_id 超过 5 分钟或已被使用）"
	case 40034128:
		// 同一个码两种语境都出现：主动推送受限（群主关了主动消息），或被动回复的
		// 时间/次数用尽（同一条消息最多被回复 5 次）。文案同时说清两种可能。
		qqError.Reason = "主动消息受限，或被动回复的时间/次数已用尽（群主关闭「主动推送消息」时也会出现）"
	case 40034105:
		// 真机换绑/切群后最常见的一类：群没给这个机器人开主动推送，或机器人本身
		// 没开通群主动消息权限；群 ID 属于别的 Bot 时也会落到这个码。
		qqError.Reason = "主动消息发送失败：群内尚未为该机器人开启「主动推送消息」，或机器人未开通群主动消息权限；请同时核对群 ID 是否属于当前机器人"
	case 304023:
		qqError.Reason = "主动消息受限：可能群主关闭了「主动推送消息」"
	case 40054005:
		// msg_id + msg_seq 撞了：我们固定 msg_seq=1 并靠 60 秒闸去重，撞到就是
		// 同一个 msg_id 被回了第二次。
		qqError.Reason = "该消息已被回复过（msg_id 与 msg_seq 重复）"
	case 40034101, 40054003:
		qqError.Reason = "机器人不在该群里（可能已被移出），请重新拉入后再试"
	case 11253:
		qqError.Reason = "该接口需要平台白名单"
	case 40054007, 40054018:
		qqError.Reason = "消息过长，平台拒绝了本次投递"
	default:
		qqError.Reason = "QQ 接口拒绝了本次请求"
		if strings.TrimSpace(message) != "" {
			qqError.Detail = strings.TrimSpace(message)
		}
	}
	return qqError
}

func transportError(err error) *QQError {
	transient := true
	if errors.Is(err, context.Canceled) {
		transient = false
	}
	return &QQError{
		Reason:    "连不上 QQ 接口",
		Transient: transient,
		Detail:    truncateErrorDetail(err),
	}
}

// truncateErrorDetail 只保留传输层错误的一小段文本：完整 URL 与请求体不进日志。
func truncateErrorDetail(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if index := strings.Index(text, "http://"); index > 0 {
		text = text[:index]
	}
	if index := strings.Index(text, "https://"); index > 0 {
		text = text[:index]
	}
	text = strings.TrimSpace(text)
	if len(text) > 160 {
		text = text[:160] + "…"
	}
	return text
}

func traceDetail(traceID string) string {
	traceID = strings.TrimSpace(traceID)
	if traceID == "" {
		return ""
	}
	return "trace_id " + traceID
}

// maxErrorDetailRunes 是单个失败细节片段的长度上限：上游 message 可能是
// 多行长文本，日志里只留足够定位的一段。
const maxErrorDetailRunes = 200

// sanitizeErrorDetailPart 把片段压成单行并截断：\r / \n 与连续空白折叠成
// 一个空格，超过上限时保留前 199 个字符加省略号（含省略号共 200 字符）。
func sanitizeErrorDetailPart(part string) string {
	fields := strings.Fields(part)
	if len(fields) == 0 {
		return ""
	}
	part = strings.Join(fields, " ")
	runes := []rune(part)
	if len(runes) > maxErrorDetailRunes {
		part = string(runes[:maxErrorDetailRunes-1]) + "…"
	}
	return part
}

// joinErrorDetail 合并失败细节：先压成单行并截断，空项跳过、重复项只留一次，
// 非空项用中文分号连起来。平台 message 与 trace_id 同时存在时两者都进日志，
// 任一为空时只保留非空项。调用方只传平台响应里的字段，不传请求体或凭据。
func joinErrorDetail(parts ...string) string {
	kept := make([]string, 0, len(parts))
	for _, raw := range parts {
		part := sanitizeErrorDetailPart(raw)
		if part == "" {
			continue
		}
		duplicate := false
		for _, existing := range kept {
			if existing == part {
				duplicate = true
				break
			}
		}
		if !duplicate {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "；")
}

// transientError 报告一次失败是否值得重试：网络错误、HTTP 5xx 与平台标记为瞬时的
// 错误码可重试；凭据、权限、长度、主动消息受限等业务错误不重试。
func transientError(err error) bool {
	var qqError *QQError
	if errors.As(err, &qqError) {
		return qqError.Transient
	}
	return false
}

// maskGroupID 只保留群 ID 前 6 位。日志、投递记录、工具输出都走这个函数。
func maskGroupID(groupOpenID string) string {
	runes := []rune(strings.TrimSpace(groupOpenID))
	if len(runes) <= 6 {
		return string(runes)
	}
	return string(runes[:6]) + "…"
}

// messageIDPrefix 是回执里可以对外展示的部分：完整 message id 没有必要出现在
// 管理员文案里，前 8 位足够对照平台日志。
func messageIDPrefix(messageID string) string {
	runes := []rune(strings.TrimSpace(messageID))
	if len(runes) <= 8 {
		return string(runes)
	}
	return string(runes[:8])
}

// BotProfile 取机器人自身信息（`GET /users/@me`，官方 50 QPS）。它只用于设置页
// 的状态卡片，失败时由调用方降级成「信息不可用」，绝不影响推送。
func (c *QQClient) BotProfile(ctx context.Context) (BotProfile, error) {
	if !c.configured() {
		return BotProfile{}, &QQError{Reason: messageAccountCredentialsMissing}
	}
	token, err := c.AccessToken(ctx)
	if err != nil {
		return BotProfile{}, err
	}
	profile, err := c.botProfileOnce(ctx, token)
	var qqError *QQError
	if err == nil || !errors.As(err, &qqError) || qqError.HTTPStatus != http.StatusUnauthorized {
		return profile, err
	}
	c.invalidateToken()
	fresh, refreshErr := c.AccessToken(ctx)
	if refreshErr != nil {
		return BotProfile{}, refreshErr
	}
	return c.botProfileOnce(ctx, fresh)
}

func (c *QQClient) botProfileOnce(ctx context.Context, token string) (BotProfile, error) {
	requestCtx, cancel := c.requestContext(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, c.baseURL+"/users/@me", nil)
	if err != nil {
		return BotProfile{}, &QQError{Reason: "构造机器人信息请求失败"}
	}
	request.Header.Set("Authorization", "QQBot "+token)
	response, err := c.http.Do(request)
	if err != nil {
		return BotProfile{}, transportError(err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return BotProfile{}, transportError(err)
	}

	var decoded struct {
		ID       string `json:"id"`
		Username string `json:"username"`
		Avatar   string `json:"avatar"`
		ErrCode  int    `json:"err_code"`
		Code     int    `json:"code"`
		Message  string `json:"message"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		if response.StatusCode >= http.StatusInternalServerError {
			return BotProfile{}, &QQError{HTTPStatus: response.StatusCode, Reason: "连不上 QQ 接口", Transient: true}
		}
		return BotProfile{}, &QQError{HTTPStatus: response.StatusCode, Reason: "QQ 机器人信息接口返回了无法解析的内容"}
	}
	if decoded.ErrCode != 0 {
		return BotProfile{}, errorForCode(decoded.ErrCode, decoded.Message, response.StatusCode)
	}
	if decoded.Code != 0 {
		return BotProfile{}, errorForCode(decoded.Code, decoded.Message, response.StatusCode)
	}
	if response.StatusCode >= http.StatusInternalServerError {
		return BotProfile{}, &QQError{HTTPStatus: response.StatusCode, Reason: "连不上 QQ 接口", Transient: true}
	}
	if response.StatusCode == http.StatusUnauthorized {
		return BotProfile{}, &QQError{HTTPStatus: response.StatusCode, Reason: "访问凭证已失效"}
	}
	if response.StatusCode >= http.StatusBadRequest {
		return BotProfile{}, &QQError{HTTPStatus: response.StatusCode, Reason: "QQ 接口拒绝了本次请求"}
	}

	// 头像：官方返回完整 URL。万一是相对路径，宁可不给也不拼一个猜的基址。
	avatar := strings.TrimSpace(decoded.Avatar)
	if avatar != "" {
		parsed, parseErr := url.Parse(avatar)
		if parseErr != nil || !parsed.IsAbs() || parsed.Host == "" {
			avatar = ""
		}
	}
	name := strings.TrimSpace(decoded.Username)
	if name == "" {
		return BotProfile{}, &QQError{HTTPStatus: response.StatusCode, Reason: "QQ 机器人信息接口没有返回昵称"}
	}
	return BotProfile{ID: strings.TrimSpace(decoded.ID), Name: name, AvatarURL: avatar}, nil
}
