package netboot //holy vibe coding

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// startFiles runs a files-only server on loopback for DIR and returns it with a cancel that stops it.
func startFiles(t *testing.T, dir string) (*Server, context.CancelFunc) {
	t.Helper()
	s := &Server{Files: dir, Bind: "127.0.0.1", FindPort: 0, HTTPPort: 0}
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- s.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-errc; err != nil {
			t.Errorf("Run: %v", err)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for s.Addr() == "" || s.SearchAddr() == "" {
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return s, cancel
}

func getFile(t *testing.T, url, rng string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestFilesOnlyServesTheFolderReadOnly(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "release.json"), []byte("0123456789"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, ".hidden"), []byte("secret"), 0o644))
	must(t, os.MkdirAll(filepath.Join(dir, "mirror", "sha256"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "mirror", "sha256", "abc"), []byte("payload"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "..escape.txt"), []byte("outside-looking"), 0o644))
	s, _ := startFiles(t, dir)
	base := "http://" + s.Addr() + "/files/"

	if code, body := getFile(t, base+"release.json", ""); code != 200 || body != "0123456789" {
		t.Fatalf("whole file: %d %q", code, body)
	}
	if code, body := getFile(t, base+"release.json", "bytes=2-4"); code != 206 || body != "234" {
		t.Fatalf("range: %d %q", code, body)
	}
	if code, body := getFile(t, base+"mirror/sha256/abc", ""); code != 200 || body != "payload" {
		t.Fatalf("nested file: %d %q", code, body)
	}
	for _, p := range []string{".hidden", "mirror", "", "missing", "mirror/.x"} {
		if code, _ := getFile(t, base+p, ""); code != http.StatusNotFound {
			t.Errorf("%q: want 404, got %d", p, code)
		}
	}
	if code, _ := getFile(t, "http://"+s.Addr()+"/files/..%2Fetc", ""); code != http.StatusNotFound {
		t.Errorf("traversal: want 404, got %d", code)
	}
	if code, _ := getFile(t, "http://"+s.Addr()+"/v1/images?model=M", ""); code != 200 {
		t.Errorf("/v1 still answers beside /files: %d", code)
	}
	if s.Sent() == 0 {
		t.Errorf("bytes sent were not counted")
	}
}

func TestFilesOnlyAnswersTheSearchForAnyModel(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "release.json"), []byte("x"), 0o644))
	s, _ := startFiles(t, dir)

	c, err := net.Dial("udp4", s.SearchAddr())
	must(t, err)
	defer c.Close()
	must(t, c.SetDeadline(time.Now().Add(3*time.Second)))
	if _, err := c.Write([]byte("HAOFIND1 SomeFutureMac1,1 0123456789abcdef")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	n, err := c.Read(buf)
	if err != nil {
		t.Fatalf("no answer to the search: %v", err)
	}
	f := strings.Fields(string(buf[:n]))
	if len(f) < 3 || f[0] != here || f[1] != "0123456789abcdef" || !strings.HasPrefix(f[2], "http://") {
		t.Fatalf("answer: %q", buf[:n])
	}
	if !strings.HasSuffix(f[2], "/") {
		t.Errorf("URL should end in /: %s", f[2])
	}
}

func TestFilesOnlyNeedsAFolderOrAnImage(t *testing.T) {
	if err := (&Server{}).Run(context.Background()); err == nil {
		t.Fatal("no bundles and no files: want an error")
	}
	missing := filepath.Join(t.TempDir(), "absent")
	if err := (&Server{Files: missing}).Run(context.Background()); err == nil {
		t.Fatal("a files folder that does not exist: want an error")
	}
}

func TestFilesAllowHookRefusesClients(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "release.json"), []byte("x"), 0o644))
	s := &Server{Files: dir, Bind: "127.0.0.1", Allow: func(string) bool { return false }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for s.Addr() == "" {
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, _ := getFile(t, fmt.Sprintf("http://%s/files/release.json", s.Addr()), ""); code != http.StatusForbidden {
		t.Fatalf("refused client: want 403, got %d", code)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
