//go:build stdioe2e && unix

package stdioe2e

import (
	"crypto/md5" //nolint:gosec // G501: the mirror protocol names files by md5; this is an identifier, not a hash of trust
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// On a local stdio server, read still fetches a file by md5 into a per-process
// read root under its temporary directory. The files read used to fetch
// outlived the process that fetched them: the cache removed a file on eviction,
// eviction only runs inside a live process, and whatever the cache held when
// the process ended stayed in the temp directory for good. These cases drive
// the REAL binary, because the promise is about what is left on disk after the
// process is gone, which no unit test can be on the far side of.
//
// The hosted saving server no longer has this path at all: its read consumes
// only the file download saved (see the HTTP suite).

const readRootPattern = "libgen-mcp-read-*"

var readPayload = []byte("A plain text book the read tool can page through.\n")

func readPayloadMD5() string {
	sum := md5.Sum(readPayload) //nolint:gosec // G401: see the import
	return hex.EncodeToString(sum[:])
}

// startReadMirror serves the three hops a libgen read-by-md5 fetch takes
// (ads.php, then get.php with its key, then the file itself) for readPayload.
func startReadMirror(t *testing.T) *mirror {
	t.Helper()
	var url string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ads.php":
			fmt.Fprintf(w, `<html><a href="get.php?md5=%s&key=READKEY">GET</a></html>`, readPayloadMD5())
		case "/get.php":
			http.Redirect(w, r, url+"/cdn/book.txt", http.StatusTemporaryRedirect)
		case "/cdn/book.txt":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Disposition", `attachment; filename="book.txt"`)
			_, _ = w.Write(readPayload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	url = srv.URL
	return &mirror{url: url}
}

// startReadSession starts a stdio server that fetches files locally, with tmp
// as its temporary directory.
func startReadSession(t *testing.T, m *mirror, tmp string) *session {
	t.Helper()
	env := baseEnv(t, m)
	env["TMPDIR"] = tmp
	env["TMP"] = tmp
	env["TEMP"] = tmp
	s := startSession(t, env)
	if got := s.call(t, initializeRequest(1)); got["error"] != nil {
		t.Fatalf("initialize failed: %v", got["error"])
	}
	return s
}

// read asks for readPayload by md5 and fails the test unless it came back as
// text.
func (s *session) read(t *testing.T) {
	t.Helper()
	args := fmt.Sprintf(`{"md5":%q}`, readPayloadMD5())
	text, isErr := toolResultText(t, s.call(t, request(2, "tools/call", `{"name":"read","arguments":`+args+`}`)))
	if isErr || !strings.Contains(text, "plain text book") {
		t.Fatalf("read did not return the book: isError=%v %.200s", isErr, text)
	}
}

// readRoots lists the read roots in tmp.
func readRoots(t *testing.T, tmp string) []string {
	t.Helper()
	roots, err := filepath.Glob(filepath.Join(tmp, readRootPattern))
	if err != nil {
		t.Fatal(err)
	}
	return roots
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

// TestReadLeavesNothingBehindAfterACleanExit is the common case and the one
// that leaked on every restart: a server that read a file and was then asked
// to stop removes the file and its directory before it exits.
func TestReadLeavesNothingBehindAfterACleanExit(t *testing.T) {
	tmp := t.TempDir()
	s := startReadSession(t, startReadMirror(t), tmp)
	s.read(t)

	if fetched := filesUnder(t, tmp); len(fetched) != 1 {
		t.Fatalf("after a read the temp directory holds %d files, want the one fetched: %v", len(fetched), fetched)
	}

	if _, exited := s.closeStdinAndWait(t, 30*time.Second); !exited {
		t.Fatal("the server did not exit after stdin was closed")
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Errorf("a clean exit left %d entries in the temp directory, first %q", len(entries), entries[0].Name())
	}
}

// TestReadRemovesWhatAKilledServerLeft covers the exit no cleanup survives: a
// server killed outright leaves its read root, and the next server to fetch a
// file from the same temp directory removes it, because the dead process's
// lock went with it.
func TestReadRemovesWhatAKilledServerLeft(t *testing.T) {
	tmp := t.TempDir()
	m := startReadMirror(t)

	killed := startReadSession(t, m, tmp)
	killed.read(t)
	loose, globErr := filepath.Glob(filepath.Join(tmp, "libgen-read-*"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(loose) > 0 {
		t.Skip("the temp directory here cannot hold a read root's lock, so the server fell back to loose directories")
	}
	if err := killed.cmd.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("killing the server: %v", err)
	}
	if _, exited := killed.waitExit(t, 10*time.Second); !exited {
		t.Fatal("the killed server was not reaped")
	}
	left := readRoots(t, tmp)
	if len(left) != 1 {
		t.Fatalf("a killed server left %d read roots, want 1 (the case needs the leftover): %v", len(left), left)
	}

	next := startReadSession(t, m, tmp)
	next.read(t)
	if _, err := os.Stat(left[0]); !os.IsNotExist(err) {
		t.Errorf("the killed server's root %q survived the next server's first read (stat err %v)", left[0], err)
	}
	if now := readRoots(t, tmp); len(now) != 1 || now[0] == left[0] {
		t.Errorf("after the next read the temp directory holds %v, want only the new server's root", now)
	}
	if _, exited := next.closeStdinAndWait(t, 30*time.Second); !exited {
		t.Fatal("the next server did not exit after stdin was closed")
	}
	if now := readRoots(t, tmp); len(now) != 0 {
		t.Errorf("the next server's clean exit left %v", now)
	}
}
