package ghapi

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientUsesGhUnixSocket(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("gh's http_unix_socket is a Unix setting")
	}
	// t.TempDir can exceed the Unix socket path limit on macOS.
	dir, err := os.MkdirTemp("", "gal")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "gh.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)

	var mu sync.Mutex
	var got []string
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, r.Host+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	stubGhConfig(t, "http_unix_socket: "+sock+"\n")
	t.Setenv("GH_TOKEN", "placeholder")
	t.Setenv("GH_ENTERPRISE_TOKEN", "placeholder")
	t.Setenv("GH_ACTIONS_LOCK_GITHUB_COM_TOKEN", "placeholder")

	c, err := New("octo.ghe.com")
	require.NoError(t, err)
	ctx := context.Background()
	var out map[string]any
	require.NoError(t, c.local.rest.DoWithContext(ctx, http.MethodGet, "repos/o/r", nil, &out))
	require.NoError(t, c.public.rest.DoWithContext(ctx, http.MethodGet, "repos/o/r", nil, &out))
	require.NoError(t, c.local.anonGet(ctx, "repos/o/r", &out))

	assert.Equal(t, []string{"api.octo.ghe.com/repos/o/r", "api.github.com/repos/o/r", "api.octo.ghe.com/repos/o/r"}, got)
}
