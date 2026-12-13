package server

import (
	"errors"
	"net/url"
	"strings"
)

// redactTokenErr 去掉错误文案里的节点 token，供 RPC / 传输请求的错误返回前调用。
//
// agent 的 RPC 与文件传输端点把 token 放在 URL 查询串里（?token=…），net/http 的
// *url.Error 会原样带出完整 URL：日志里一行 `Post "https://…/rpc?token=…"` 就等于把
// 节点 token 写进了 supervisord / journald（2026-12-13 实测：TLS 握手超时那行）。
//
// 两步处理：① 就地清空 *url.Error 的查询串（路径等其余信息保留，按传输下发的
// transfer_token 一并消失）；② 文案里若仍残留 token（自定义传输、其它包装），包一层
// redactedError 替换掉 token。错误链不变，errors.Is / errors.As 对原错误的判断照常工作。
func redactTokenErr(err error) error {
	if err == nil {
		return nil
	}
	stripURLQuery(err)
	token := flags.Token
	if token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	return &redactedError{msg: strings.ReplaceAll(err.Error(), token, "[redacted]"), cause: err}
}

// stripURLQuery 就地清空错误链上 *url.Error 的查询串与 fragment。
func stripURLQuery(err error) {
	var ue *url.Error
	if !errors.As(err, &ue) || ue == nil {
		return
	}
	if u, parseErr := url.Parse(ue.URL); parseErr == nil {
		u.RawQuery = ""
		u.Fragment = ""
		ue.URL = u.String()
	}
	if ue.Err != nil && ue.Err != ue {
		stripURLQuery(ue.Err)
	}
}

// redactedError 只替换文案，Unwrap 仍指向原错误。
type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }

func (e *redactedError) Unwrap() error { return e.cause }
