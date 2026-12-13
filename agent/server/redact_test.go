package server

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func withTestToken(t *testing.T, token string) {
	t.Helper()
	old := flags.Token
	flags.Token = token
	t.Cleanup(func() { flags.Token = old })
}

// 2026-12-13 实测泄露的那一行：TLS 握手超时时 net/http 把带 token 的完整 URL 打进日志。
func TestRedactTokenErrStripsQueryFromURLError(t *testing.T) {
	withTestToken(t, "SECRET-NODE-TOKEN")
	inner := errors.New("net/http: TLS handshake timeout")
	err := &url.Error{
		Op:  "Post",
		URL: "https://hub.example/api/clients/v2/rpc?token=SECRET-NODE-TOKEN",
		Err: inner,
	}

	got := redactTokenErr(err)

	const want = `Post "https://hub.example/api/clients/v2/rpc": net/http: TLS handshake timeout`
	if got.Error() != want {
		t.Fatalf("Error() = %q, want %q", got.Error(), want)
	}
	if !errors.Is(got, inner) {
		t.Fatal("error chain must be preserved")
	}
}

func TestRedactTokenErrRewritesWrappedURLErrorInPlace(t *testing.T) {
	withTestToken(t, "SECRET")
	ue := &url.Error{Op: "Post", URL: "https://hub.example/rpc?token=SECRET", Err: errors.New("boom")}
	err := fmt.Errorf("upload: %w", ue)

	got := redactTokenErr(err)

	if strings.Contains(got.Error(), "SECRET") {
		t.Fatalf("token still present: %q", got.Error())
	}
	var target *url.Error
	if !errors.As(got, &target) {
		t.Fatal("wrapped *url.Error must stay reachable via errors.As")
	}
	if target != ue {
		t.Fatal("url.Error should be redacted in place, not replaced")
	}
}

func TestRedactTokenErrHidesTransferTokenToo(t *testing.T) {
	withTestToken(t, "NODE")
	err := &url.Error{
		Op:  "Post",
		URL: "https://hub.example/api/clients/transfer/id1?token=NODE&transfer_token=XFER-1",
		Err: errors.New("EOF"),
	}

	got := redactTokenErr(err).Error()

	const want = `Post "https://hub.example/api/clients/transfer/id1": EOF`
	if got != want {
		t.Fatalf("Error() = %q, want %q", got, want)
	}
}

func TestRedactTokenErrWrapsResidualTokenInPlainErrors(t *testing.T) {
	withTestToken(t, "SECRET")
	plain := errors.New(`dial tcp: handshake failed for "SECRET"`)

	got := redactTokenErr(plain)

	const want = `dial tcp: handshake failed for "[redacted]"`
	if got.Error() != want {
		t.Fatalf("Error() = %q, want %q", got.Error(), want)
	}
	if !errors.Is(got, plain) {
		t.Fatal("original error must stay reachable via errors.Is")
	}
}

func TestRedactTokenErrIsNoopWhenNothingToHide(t *testing.T) {
	withTestToken(t, "")
	plain := errors.New("nothing secret here")
	if got := redactTokenErr(plain); got != plain {
		t.Fatalf("expected the same error value, got %#v", got)
	}
	if got := redactTokenErr(nil); got != nil {
		t.Fatalf("nil must stay nil, got %#v", got)
	}

	withTestToken(t, "SECRET")
	other := errors.New("some unrelated failure")
	if got := redactTokenErr(other); got != other {
		t.Fatalf("errors without the token must be returned unchanged, got %#v", got)
	}
}
