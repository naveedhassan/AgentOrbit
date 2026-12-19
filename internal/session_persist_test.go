package internal

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"strings"
	"testing"
)

// Without a sqlite3 CLI in the image the checkpoint is skipped after the
// first try and logged once (the copy includes the WAL, so it is consistent).
func TestPreserveSkipsMissingSQLiteCLIQuietly(t *testing.T) {
	noSQLiteCLI.Store(false)
	t.Cleanup(func() { noSQLiteCLI.Store(false) })
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	rt := &fakeRuntime{execFn: func(id string, cmd []string) ([]byte, error) {
		return []byte(`OCI runtime exec failed: exec: "sqlite3": executable file not found in $PATH: unknown`), errors.New("exit status 126")
	}}
	dir := t.TempDir()
	for i := 0; i < 3; i++ {
		ex := &Execution{ID: "abcdef12-0000"}
		if err := preserveSession(context.Background(), rt, ex, "sb-x", dir); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(buf.String(), "no sqlite3"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, buf.String())
	}
	if strings.Contains(buf.String(), "wal checkpoint (non-fatal)") {
		t.Errorf("still logs every preserve:\n%s", buf.String())
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if len(rt.execs) != 1 {
		t.Errorf("sqlite3 tried %d times, want once: %v", len(rt.execs), rt.execs)
	}
	if len(rt.copies) != 3 || !strings.Contains(rt.copies[0], "/home/agent/.local/share/opencode/.") {
		t.Errorf("the whole session dir (WAL included) must be copied: %v", rt.copies)
	}
}

// orderRuntime notes whether the session directory was made before the copy.
type orderRuntime struct {
	*fakeRuntime
	mkdirBeforeCopy bool
}

func (r *orderRuntime) CopyIn(ctx context.Context, id, src, dst string) error {
	for _, e := range r.fakeRuntime.execs {
		if strings.Contains(e, "mkdir -p") {
			r.mkdirBeforeCopy = true
		}
	}
	return r.fakeRuntime.CopyIn(ctx, id, src, dst)
}

// A runner image's entrypoint may not have created /home/agent/.local/share
// yet when a session is restored into a new sc- container.
func TestRestoreSessionCreatesTheSessionDirBeforeCopying(t *testing.T) {
	rt := &orderRuntime{fakeRuntime: &fakeRuntime{}}
	ex := &Execution{ID: "exec-123456789", SessionPath: t.TempDir()}
	if err := restoreSession(context.Background(), rt, ex, "sc-x", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if !rt.mkdirBeforeCopy {
		t.Fatalf("copy ran before the session dir was made; execs: %v", rt.execs)
	}
	first := rt.execs[0]
	for _, want := range []string{"/home/agent/.local/share/opencode", AgentUID} {
		if !strings.Contains(first, want) {
			t.Errorf("prepare exec %q lacks %q", first, want)
		}
	}
}
