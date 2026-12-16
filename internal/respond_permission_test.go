package internal

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func respondTo(t *testing.T, status int, body string) (error, string, string) {
	t.Helper()
	var path, got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	defer srv.Close()
	err := NewOpenCodeClient("pw").RespondPermission(context.Background(), strings.TrimPrefix(srv.URL, "http://"), "ses_1", "per_1", "once")
	return err, path, got
}

func TestRespondPermissionPostsTheReply(t *testing.T) {
	err, path, body := respondTo(t, 200, "true")
	if err != nil || path != "/session/ses_1/permissions/per_1" || !strings.Contains(body, `"once"`) {
		t.Errorf("err=%v path=%s body=%s", err, path, body)
	}
}

func TestRespondPermissionAlreadyAnsweredIsNotAnError(t *testing.T) {
	if err, _, _ := respondTo(t, 404, `{"_tag":"PermissionNotFoundError","requestID":"per_1"}`); err != nil {
		t.Errorf("already answered: %v", err)
	}
}

func TestRespondPermissionOtherFailuresAreErrors(t *testing.T) {
	if err, _, _ := respondTo(t, 404, `{"_tag":"SessionNotFoundError"}`); err == nil {
		t.Error("a missing session must stay an error")
	}
	if err, _, _ := respondTo(t, 500, `boom`); err == nil {
		t.Error("500 must stay an error")
	}
}
