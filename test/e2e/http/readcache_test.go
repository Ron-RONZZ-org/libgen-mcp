//go:build httpe2e && unix

package httpe2e

import (
	"context"
	"crypto/md5" //nolint:gosec // G501: the mirror protocol names files by md5; this is an identifier, not a hash of trust
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A hosted server that fetches files saves them on its own disk, and its read
// tool consumes only what download saved: read takes the absolute path download
// returned and never fetches a file body itself. These cases drive the REAL
// binary, because that decision is made in package main from the flags the
// process was started with.

// readPayload is the file the stand-in mirror serves; the libgen source checks
// the bytes it receives against the md5 it asked for, so the identifier is
// derived from it rather than invented.
var readPayload = []byte("A plain text book the read tool can page through.\n")

func readPayloadMD5() string {
	sum := md5.Sum(readPayload) //nolint:gosec // G401: see the import
	return hex.EncodeToString(sum[:])
}

// startReadMirror serves the three hops a libgen download takes (ads.php, then
// get.php with its key, then the file itself) for readPayload.
func startReadMirror(t *testing.T) *mirror {
	t.Helper()
	var m *mirror
	m = startMirror(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ads.php":
			fmt.Fprintf(w, `<html><a href="get.php?md5=%s&key=READKEY">GET</a></html>`, readPayloadMD5())
		case "/get.php":
			http.Redirect(w, r, m.url+"/cdn/book.txt", http.StatusTemporaryRedirect)
		case "/cdn/book.txt":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Disposition", `attachment; filename="book.txt"`)
			_, _ = w.Write(readPayload)
		default:
			http.NotFound(w, r)
		}
	})
	return m
}

// readServer is one server process this file starts itself, with its download
// directory named so a test can find the file download saved.
type readServer struct {
	*server
	cmd         *exec.Cmd
	downloadDir string
	stopped     chan error
	exited      chan struct{}
}

// startReadServer starts the binary with fetching on (a hosted saving server)
// against m, with tmp as its temp directory.
func startReadServer(t *testing.T, m *mirror, tmp string) *readServer {
	t.Helper()
	port := freePort(t)
	addr := fmt.Sprintf("127.0.0.1:%d", port)
	downloadDir := t.TempDir()
	home := t.TempDir()
	seedHTTPMirrorCache(t, home, m.url)
	//nolint:gosec // G204: the binary this package built, on a port it reserved
	cmd := exec.CommandContext(context.Background(), serverBinary(t), "--http", addr)
	cmd.Env = append(os.Environ(), "LIBGEN_MCP_LOG_LEVEL=info",
		"HOME="+home, "XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"LIBGEN_MCP_DOWNLOAD_DIR="+downloadDir,
		"LIBGEN_MCP_SERVER_FETCH=true", "TMPDIR="+tmp,
		"LIBGEN_MCP_TIMEOUT=5s", "LIBGEN_MCP_RETRY_ATTEMPTS=1",
		"HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1",
		"NO_PROXY=127.0.0.1,localhost")
	for k, v := range mirrorEnv(m) {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the server: %v", err)
	}
	rs := &readServer{
		server:      &server{baseURL: "http://" + addr, logs: func() string { return "" }},
		cmd:         cmd,
		downloadDir: downloadDir,
		stopped:     make(chan error, 1),
		exited:      make(chan struct{}),
	}
	go func() {
		rs.stopped <- cmd.Wait()
		close(rs.exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-rs.exited
	})
	waitHealthy(t, rs.server)
	return rs
}

// seedHTTPMirrorCache writes a fresh mirror cache into the child's home naming
// only the fixture mirror, so no test can reach a real mirror even on a failover.
func seedHTTPMirrorCache(t *testing.T, home, mirrorURL string) {
	t.Helper()
	dir := filepath.Join(home, ".cache", "libgen-mcp")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"fetched_at": time.Now().UTC(),
		"mirrors":    []string{mirrorURL},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"mirrors.json", "annas-mirrors.json"} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// download asks the server to save readPayload by md5 and returns the saved
// path it reports.
func (rs *readServer) download(t *testing.T) string {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"download","arguments":{"md5":%q}}}`, readPayloadMD5())
	reply := rs.do(t, request{body: body})
	if reply.status != http.StatusOK || strings.Contains(reply.body, `"isError":true`) {
		t.Fatalf("download did not save the book: %d %s", reply.status, truncate(reply.body))
	}
	m := regexp.MustCompile(`"path":"([^"]+)"`).FindStringSubmatch(reply.body)
	if len(m) != 2 {
		t.Fatalf("download reply carries no saved path: %s", truncate(reply.body))
	}
	return m[1]
}

// readPath asks the server to read the file at path and fails the test unless
// the book's text came back.
func (rs *readServer) readPath(t *testing.T, path string) {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"path":%q}}}`, path)
	reply := rs.do(t, request{body: body})
	if reply.status != http.StatusOK || strings.Contains(reply.body, `"isError":true`) || !strings.Contains(reply.body, "plain text book") {
		t.Fatalf("read did not return the book: %d %s", reply.status, truncate(reply.body))
	}
}

// stop sends sig and waits for the process to end.
func (rs *readServer) stop(t *testing.T, sig os.Signal) {
	t.Helper()
	if err := rs.cmd.Process.Signal(sig); err != nil {
		t.Fatalf("signaling the server: %v", err)
	}
	select {
	case <-rs.stopped:
	case <-time.After(30 * time.Second):
		t.Fatalf("the server outlived %v by 30s", sig)
	}
}

// filesUnder lists every regular file beneath dir.
func filesUnder(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestHostedReadRefusesMD5AndDoesNotFetch pins the download-first contract at
// the protocol level: a hosted saving server's read schema does not offer md5,
// so a call that names it is refused before any fetch, and the server's temp
// directory stays empty.
func TestHostedReadRefusesMD5AndDoesNotFetch(t *testing.T) {
	tmp := t.TempDir()
	rs := startReadServer(t, startReadMirror(t), tmp)
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"read","arguments":{"md5":%q}}}`, readPayloadMD5())
	reply := rs.do(t, request{body: body})
	if !strings.Contains(reply.body, `"isError":true`) && !strings.Contains(reply.body, `"error"`) {
		t.Fatalf("a hosted saving server accepted read by md5: %s", truncate(reply.body))
	}
	if fetched := filesUnder(t, tmp); len(fetched) != 0 {
		t.Errorf("a refused read left %d temp file(s): %v", len(fetched), fetched)
	}
	rs.stop(t, syscall.SIGTERM)
}

// TestHostedReadConsumesDownloadedFile covers the path a hosted saving server
// does serve: download saves the file once into the download directory, and
// read opens the path it returned without fetching upstream again. Nothing is
// fetched into the temp directory, and a clean exit leaves nothing behind.
func TestHostedReadConsumesDownloadedFile(t *testing.T) {
	tmp := t.TempDir()
	rs := startReadServer(t, startReadMirror(t), tmp)
	saved := rs.download(t)
	if !strings.HasPrefix(saved, rs.downloadDir+string(os.PathSeparator)) {
		t.Fatalf("download saved %q outside its download directory %q", saved, rs.downloadDir)
	}
	rs.readPath(t, saved)
	if fetched := filesUnder(t, tmp); len(fetched) != 0 {
		t.Errorf("read fetched %d temp file(s) though it was given a saved path: %v", len(fetched), fetched)
	}

	rs.stop(t, syscall.SIGTERM)
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("a clean exit left %d entries in the temp directory, first %q", len(entries), entries[0].Name())
	}
}
