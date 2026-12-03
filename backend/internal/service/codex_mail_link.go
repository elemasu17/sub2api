package service

import (
	"errors"
	"fmt"
	"html"
	"net/url"
)

type CodexMailLink struct {
	origin            url.URL
	userCode, binding string
}

func NewCodexMailLink(origin, code, binding string) (*CodexMailLink, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery {
		return nil, errors.New("Codex verification requires an HTTPS server.frontend_url origin")
	}
	if !codexUserCode.MatchString(code) || !codexBinding.MatchString(binding) {
		return nil, errCodexGone
	}
	return &CodexMailLink{origin: *u, userCode: code, binding: binding}, nil
}

func (l *CodexMailLink) body(email, code string) string {
	u := l.origin
	u.Path = "/codex/verify"
	fragment := url.Values{"user_code": {l.userCode}, "binding": {l.binding}, "email": {email}, "verify_code": {code}}
	// Append the encoded form directly, avoiding a second round of escaping.
	href := u.String() + "#" + fragment.Encode()
	return fmt.Sprintf(`<p>你正在为本机 Codex 注册账号，请先核对安装器上的设备码 <strong>%s</strong>。</p><p><a href="%s">返回原注册页面确认邮箱</a></p><p>也可以在原注册页面输入验证码 <strong>%s</strong>。如果不是你发起的注册，请忽略此邮件。</p>`,
		html.EscapeString(l.userCode), html.EscapeString(href), html.EscapeString(code))
}
