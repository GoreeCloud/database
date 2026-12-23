// Package serve holds what the data API and the administration API share: private
// files, a connection to GoreeCloud Identity, and a private Unix socket. It knows
// nothing about databases.
package serve

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/GoreeCloud/database/internal/engine"
	"github.com/GoreeCloud/identity/integrations/oidc/accesstoken"
)

// Decode reads one private JSON file and refuses unknown fields.
func Decode(path string, into any) error {
	raw, err := engine.ReadPrivate(path)
	if err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(into) != nil {
		return errors.New("invalid or unknown JSON field")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing data")
	}
	return nil
}

// Identity says how one service asks GoreeCloud Identity about its callers.
type Identity struct {
	Issuer, Audience, KeyFile, CAFile string
	Callers                           map[string]accesstoken.CallerType
}

// Verifier connects to Identity as one service.
func Verifier(ctx context.Context, c Identity) (*accesstoken.Verifier, error) {
	key, err := accesstoken.LoadClientKey(c.KeyFile)
	if err != nil {
		return nil, errors.New("API configuration: key_file is not a private P-256 key file (mode 0600)")
	}
	var roots *x509.CertPool
	if c.CAFile != "" {
		pem, err := engine.ReadPrivate(c.CAFile)
		roots = x509.NewCertPool()
		if err != nil || !roots.AppendCertsFromPEM(pem) {
			return nil, errors.New("API configuration: ca_file is not a private PEM file")
		}
	}
	v, err := accesstoken.Connect(ctx, accesstoken.Config{Issuer: c.Issuer, Audience: c.Audience, Key: key, Callers: c.Callers, RootCAs: roots})
	if err != nil {
		return nil, fmt.Errorf("connect to Identity: %w", err)
	}
	return v, nil
}

// Bearer accepts one Authorization header in the usual form. A token anywhere
// else is ignored.
func Bearer(r *http.Request) (string, bool) {
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return "", false
	}
	kind, token, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(kind, "Bearer") || token == "" || strings.ContainsAny(token, " ,") {
		return "", false
	}
	return token, true
}

// Run answers on a private socket until ctx ends. Only the user that started the
// program can reach it.
func Run(ctx context.Context, handler http.Handler, socket string, log *slog.Logger, slowest time.Duration) error {
	listener, err := listen(socket)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second,
		WriteTimeout: slowest, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10,
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	log.Info("ready")
	select {
	case err := <-stopped:
		return err
	case <-ctx.Done():
		drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), slowest)
		defer cancel()
		return server.Shutdown(drain)
	}
}

// locked is a listener that holds the lock on its socket path until it closes.
type locked struct {
	net.Listener
	lock *os.File
}

func (l *locked) Close() error {
	err := l.Listener.Close()
	_ = l.lock.Close()
	return err
}

// listen takes a lock first, so that two processes never share a socket path. A
// killed process leaves its socket behind but not its lock. Only such a socket is
// replaced, and never another kind of file. The directory must be private to
// this user.
func listen(path string) (net.Listener, error) {
	info, err := os.Stat(filepath.Dir(path))
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("the socket directory must exist with mode 0700")
	}
	inUse := errors.New("another process is using the socket path")
	lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, errors.New("cannot open the lock file beside the socket")
	}
	fail := func(err error) (net.Listener, error) {
		_ = lock.Close()
		return nil, err
	}
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return fail(inUse)
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode().Type() != os.ModeSocket {
			return fail(errors.New("the socket path is taken by something that is not a socket"))
		}
		// Another program might not know about the lock.
		if other, err := net.DialTimeout("unix", path, time.Second); err == nil {
			_ = other.Close()
			return fail(inUse)
		}
		if err := os.Remove(path); err != nil {
			return fail(errors.New("cannot remove the socket of a process that was killed"))
		}
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return fail(err)
	}
	return &locked{l, lock}, nil
}

// Probe asks a running server without a token and expects a refusal. It shows
// that the server answers, not that Identity or the engine does.
func Probe(ctx context.Context, socket string) error {
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}}}
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://probe/v1/projects", nil)
	if err != nil {
		return err
	}
	response, err := client.Do(r)
	if err != nil {
		return errors.New("the server does not answer")
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		return fmt.Errorf("unexpected status %d", response.StatusCode)
	}
	return nil
}
