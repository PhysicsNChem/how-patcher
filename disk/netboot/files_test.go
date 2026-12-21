package netboot //holy vibe coding

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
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

func getBody(t *testing.T, method, url string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	must(t, err)
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	must(t, err)
	return resp.StatusCode, resp.Header, b
}

// REPLACE TestFilesOnlyServesTheFolderReadOnly with this:
func TestFilesOnlySizeAndTar(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "README.txt"), []byte("hello hao"), 0o644))
	sub := filepath.Join(dir, "payload")
	must(t, os.MkdirAll(sub, 0o755))
	must(t, os.WriteFile(filepath.Join(sub, "data.bin"), []byte{1, 2, 3, 4, 5}, 0o644))

	hasSymlink := false
	if err := os.Symlink("/nonexistent/host/target", filepath.Join(sub, "link-target")); err == nil {
		hasSymlink = true
	}

	var expectedSize int64
	must(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		expectedSize += info.Size()
		return nil
	}))

	s, _ := startFiles(t, dir)
	base := "http://" + s.Addr()

	// /size
	code, _, body := getBody(t, http.MethodGet, base+"/size")
	if code != http.StatusOK || !strings.HasSuffix(string(body), "\n") {
		t.Fatalf("/size = %d %q", code, body)
	}
	gotSize, err := strconv.ParseInt(strings.TrimSpace(string(body)), 10, 64)
	if err != nil || gotSize != expectedSize {
		t.Fatalf("/size = %d (err=%v), want %d", gotSize, err, expectedSize)
	}

	// /hao.tar
	code, hdrs, body := getBody(t, http.MethodGet, base+"/hao.tar")
	if code != http.StatusOK {
		t.Fatalf("/hao.tar = %d", code)
	}
	if ct := hdrs.Get("Content-Type"); ct != "application/x-tar" {
		t.Fatalf("Content-Type = %q, want application/x-tar", ct)
	}

	tr := tar.NewReader(bytes.NewReader(body))
	seen := map[string]bool{}
	var gotLink string
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		must(t, err)
		if strings.HasPrefix(hdr.Name, "/") || strings.Contains(hdr.Name, "..") || strings.HasPrefix(hdr.Name, filepath.Base(dir)+"/") {
			t.Fatalf("unexpected tar name: %q", hdr.Name)
		}
		clean := strings.TrimSuffix(hdr.Name, "/")
		seen[clean] = true
		switch clean {
		case "README.txt":
			b, _ := io.ReadAll(tr)
			if string(b) != "hello hao" {
				t.Fatalf("README.txt = %q", b)
			}
		case "payload/data.bin":
			b, _ := io.ReadAll(tr)
			if !bytes.Equal(b, []byte{1, 2, 3, 4, 5}) {
				t.Fatalf("data.bin mismatch")
			}
		case "payload/link-target":
			if hdr.Typeflag != tar.TypeSymlink {
				t.Fatalf("expected symlink, got %v", hdr.Typeflag)
			}
			gotLink = hdr.Linkname
		}
	}
	for _, want := range []string{"README.txt", "payload", "payload/data.bin"} {
		if !seen[want] {
			t.Fatalf("missing %q in %v", want, seen)
		}
	}
	if hasSymlink && gotLink != "/nonexistent/host/target" {
		t.Fatalf("symlink = %q", gotLink)
	}

	// Non-GET -> 405
	for _, p := range []string{"/size", "/hao.tar"} {
		req, _ := http.NewRequest(http.MethodPost, base+p, nil)
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d, want 405", p, resp.StatusCode)
		}
	}

	// Retired / unknown paths -> 404
	for _, p := range []string{"/files/README.txt", "/release.json", "/anything"} {
		if code, _, _ := getBody(t, http.MethodGet, base+p); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, code)
		}
	}

	// /v1 still works alongside files-only mode
	if code, _, _ := getBody(t, http.MethodGet, base+"/v1/images?model=M"); code != http.StatusOK {
		t.Errorf("/v1/images = %d, want 200", code)
	}
}

func TestFilesOnlyAnswersTheSearchForAnyModel(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "release.json"), []byte("x"), 0o644))
	s, _ := startFiles(t, dir)

	c, err := net.Dial("udp4", s.SearchAddr())
	must(t, err)
	defer func(c net.Conn) {
		err := c.Close()
		if err != nil {
			println(err)
		}
	}(c)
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

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
