package serve

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func place(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "gc-serve") // A socket path must be short.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "api.sock")
}

// leftover makes the socket that a killed process leaves behind.
func leftover(t *testing.T, path string) net.Listener {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	l.(*net.UnixListener).SetUnlinkOnClose(false)
	return l
}

func TestAServerComesBackAfterItWasKilled(t *testing.T) {
	path := place(t)
	_ = leftover(t, path).Close()
	l, err := listen(path)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := listen(path); err == nil {
		_ = other.Close()
		t.Error("two servers share one path")
	}
	if c, err := net.Dial("unix", path); err != nil {
		t.Error("the second attempt disturbed the first server")
	} else {
		_ = c.Close()
	}
	_ = l.Close()
	if l, err = listen(path); err != nil {
		t.Fatal("not free after an ordinary stop: ", err)
	}
	_ = l.Close()
}

// Two processes start at the same moment. The first has the lock and has not
// replaced the leftover socket yet.
func TestTheLockDecidesBetweenTwoStarts(t *testing.T) {
	path := place(t)
	_ = leftover(t, path).Close()
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if l, err := listen(path); err == nil {
		_ = l.Close()
		t.Error("started although another process has the lock")
	}
	_ = lock.Close()
	l, err := listen(path)
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
}

func TestAServerTakesNothingFromOthers(t *testing.T) {
	path := place(t)
	other := leftover(t, path) // It runs, and knows nothing about the lock.
	if l, err := listen(path); err == nil {
		_ = l.Close()
		t.Error("took the socket of a running program")
	}
	if c, err := net.Dial("unix", path); err != nil {
		t.Error("the running program lost its socket")
	} else {
		_ = c.Close()
	}
	_ = other.Close()
	_ = os.Remove(path)

	if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := listen(path); err == nil {
		t.Error("replaced a file")
	}
	if raw, _ := os.ReadFile(path); string(raw) != "keep" {
		t.Error("the file is gone")
	}
	_ = os.Remove(path)
	target := filepath.Join(filepath.Dir(path), "target.sock")
	_ = leftover(t, target).Close()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := listen(path); err == nil {
		t.Error("followed a link")
	}
	_ = os.Remove(path)
	if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := listen(path); err == nil {
		t.Error("accepted a directory that others can enter")
	}
}

func TestProbe(t *testing.T) {
	path := place(t)
	if Probe(t.Context(), path) == nil {
		t.Error("nothing runs")
	}
	for status, healthy := range map[int]bool{401: true, 200: false, 503: false} {
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			done <- Run(ctx, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }), path, slog.New(slog.DiscardHandler), time.Second)
		}()
		var err error
		for range 100 {
			if err = Probe(t.Context(), path); err == nil || err.Error() != "the server does not answer" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if (err == nil) != healthy {
			t.Errorf("status %d: %v", status, err)
		}
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}
