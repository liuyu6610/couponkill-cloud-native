package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/apperr"
	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/authx"
	"github.com/liuyu6610/couponkill-cloud-native/internal/platform/logx"
)

// bearerToken 从 Authorization 头取出 Bearer 令牌（scheme 不区分大小写）。令牌只从该头读取，不接受查询参数。
func bearerToken(header string) (string, bool) {
	scheme, token, found := strings.Cut(strings.TrimSpace(header), " ")
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token = strings.TrimSpace(token)
	return token, token != ""
}

// authenticate 处理令牌与身份头。入站的身份头在 Handler 入口已被剥离，所以这里写入的是唯一的身份来源。
//
//   - 需要登录的路径：令牌缺失/无效/会话失效一律拒绝（401，会话存储故障且 fail-closed 时 503），
//     通过后把已签名的身份头写进转发给上游的请求。
//   - 免登录路径：身份是可选的（见 optionalIdentity），任何令牌问题都只降级为匿名，绝不拒绝请求。
func (g *Gateway) authenticate(c *gin.Context) {
	st := stateOf(c)
	raw, hasToken := bearerToken(c.GetHeader("Authorization"))
	if st.public {
		if hasToken {
			g.optionalIdentity(c, st, raw)
		}
		c.Next()
		return
	}
	if !hasToken {
		g.fail(c, reasonUnauthenticated, apperr.AuthFail)
		return
	}
	if reason, err := g.establishIdentity(c, st, raw, false); err != nil {
		g.fail(c, reason, err)
		return
	}
	c.Next()
}

// optionalIdentity 在免登录路径上尝试建立身份：令牌与受保护路径用同一套校验（JWT + 会话），
// 全部通过才写入已签名的身份头，下游（例如 coupon 服务）据此让管理员看到停用券。
// 任何一步失败（令牌不合法/过期/已吊销、会话存储出错或超时）都按匿名继续，不写身份头，也不是 401/5xx：
// 免登录路径必须对未登录和带着过期令牌的浏览器一直可用。降级只计数（原因标签与拒绝指标一致）并记 Debug 日志。
func (g *Gateway) optionalIdentity(c *gin.Context, st *reqState, raw string) {
	reason, err := g.establishIdentity(c, st, raw, true)
	if err == nil {
		return
	}
	g.metrics.identityDropped.WithLabelValues(reason).Inc()
	logx.From(c.Request.Context()).Debug("public request continues anonymously",
		"reason", reason, "path", c.Request.URL.Path, "err", err)
}

// establishIdentity 校验令牌（算法固定、必须带 exp、校验 iss/aud）与会话，通过后给转发请求写入已签名的身份头，
// 并把身份放进请求 ctx 与访问日志字段。失败时返回拒绝原因标签与错误，且不留下任何身份头。
// optional 为 true（免登录路径）时，会话存储出错或超时一律视为失败，不适用 fail-open：
// 无法确认会话是否仍有效时，宁可匿名，也不能把可能已吊销的令牌当成身份放行。
func (g *Gateway) establishIdentity(c *gin.Context, st *reqState, raw string, optional bool) (string, error) {
	sess, err := g.tokens.Verify(raw)
	if err != nil {
		return reasonTokenInvalid, err
	}
	if err := g.checkSession(c, sess.JTI, optional); err != nil {
		reason := reasonSessionRevoked
		if errors.Is(err, apperr.SystemBusy) {
			reason = reasonSessionStore
		}
		return reason, err
	}
	if err := g.applyIdentity(c.Request.Header, sess.Identity); err != nil {
		// 令牌里的角色无法被安全编码进签名头：当作无效令牌处理。
		return reasonTokenInvalid, apperr.TokenInvalid.WithCause(err)
	}
	id := sess.Identity
	st.identity = &id
	ctx := authx.WithIdentity(c.Request.Context(), id)
	c.Request = c.Request.WithContext(logx.With(ctx, "user_id", id.UserID))
	return "", nil
}

// checkSession 查询会话是否有效（吊销检查关闭时直接通过）。
// 会话存储出错或超时（Redis 超时 CK_GATEWAY_REDIS_TIMEOUT）时：受保护路径上 fail-open 放行并计数告警、
// fail-closed 返回 503；optional（免登录路径）则不放行，同样返回错误由调用方降级为匿名。
// 会话不存在（已登出/已吊销/从未登录）一律是 AuthFail。
func (g *Gateway) checkSession(c *gin.Context, jti string, optional bool) error {
	if !g.cfg.RevocationEnabled {
		return nil
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), g.cfg.RedisTimeout)
	defer cancel()
	active, err := g.revoker.Active(ctx, jti)
	if err != nil {
		if g.cfg.RevocationFailOpen && !optional {
			g.metrics.failOpen.Inc()
			logx.From(c.Request.Context()).Warn("session store unavailable, failing open", "err", err)
			return nil
		}
		return apperr.SystemBusy.WithCause(fmt.Errorf("session store unavailable: %w", err))
	}
	if !active {
		return apperr.AuthFail.WithMessage("登录已失效，请重新登录")
	}
	return nil
}
