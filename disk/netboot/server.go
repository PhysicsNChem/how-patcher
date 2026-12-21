// Package netboot offers image bundles to a Mac's installer over the network, read-only, after a handshake the people at
// both Macs confirm: the images half of src/installer/netboot/netboot-server.py, message for message (its README, "The
// handshake"). The target finds the server by a UDP search, lists the bundles, opens a session, and gets the image's
// files only once this Mac's user has said the six digits on both screens are the same. ssdinstall is the target's end.
// Booting the target's Recovery (BSDP, TFTP) is not here.
package netboot

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// The handshake's labels: changing one changes every code, and both ends must agree.
const (
	commitLabel = "hao-netboot commit v1\x00"
	codeLabel   = "hao-netboot code v1\x00"
	find, here  = "HAOFIND1", "HAOHERE1"
	pendingMax  = 4                // requests waiting for this Mac's user at once; more are refused
	pendingTTL  = 15 * time.Minute // a request not confirmed in this time expires
	formLimit   = 4096
)

// Ports are the HTTP ports tried in order when no port is given: the target learns the one taken from the search.
var Ports = []int{8080, 8090, 8091, 8092, 8093, 8094, 8095, 8096, 8097, 8098, 8099}

var (
	bundleFile = regexp.MustCompile(`^(IMAGE|index\.bin|head\.bin|tail\.bin|stream\.\d{3}|FINISH\.json)$`)
	bundleID   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._,+-]{0,99}$`)
	nonceText  = regexp.MustCompile(`^[0-9a-f]{16,64}$`)
)

// Request is a target's request this Mac's user answers.
type Request struct {
	Client string // the target's address
	Model  string
	Image  string // the bundle's id
	Code   string // "123 456", as the target shows it
	Bytes  int64  // what the image's files hold
}

// Server offers the bundle folders in Bundles. Run serves until its context ends, or with Once until a target reports
// one verified install.
type Server struct {
	Bundles  []string // bundle folders; each is offered under its folder's name
	Bind     string   // the address to listen on; "" is every address
	HTTPPort int      // 0: the first free one of Ports
	FindPort int      // 4012; 0: any (tests)
	Name     string   // what the search's answer calls this Mac; "" is its host name
	Once     bool
	Files    string
	Allow    func(client string) bool
	// Confirm asks this Mac's user whether the target shows the request's code; one request at a time, oldest first.
	// An error other than the context's end refuses the request.
	Confirm func(ctx context.Context, r Request) (bool, error)
	Log     func(text string) // one line of what happened; nil logs nothing

	mu       sync.Mutex
	sessions map[string]*session
	queue    chan *session
	sent     atomic.Int64 // bytes of image files sent to confirmed sessions
	done     chan struct{}
	doneOnce sync.Once
	httpAddr string
	findAddr string
}

type session struct {
	id, client, model, image, folder string
	digest                           []byte
	serverNonce                      [32]byte
	code                             string
	state                            string // new -> waiting -> confirmed | refused | expired; confirmed -> done
	created                          time.Time
	changed                          chan struct{} // closed and replaced whenever state changes
}

// Sent is how many bytes of image files confirmed targets have read so far.
func (s *Server) Sent() int64 { return s.sent.Load() }

// Addr is the HTTP address the server listens on, once Run has started it.
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.httpAddr
}

// SearchAddr is the UDP address the search is answered on, once Run has started it.
func (s *Server) SearchAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findAddr
}

func (s *Server) logf(format string, args ...any) {
	if s.Log != nil {
		s.Log(fmt.Sprintf(format, args...))
	}
}

// Run serves HTTP and the search until CTX ends (nil) or, with Once, until one verified install. It refuses to start
// on a folder that holds no bundle or a name that is not a bundle's.
func (s *Server) Run(ctx context.Context) error {
	if len(s.Bundles) == 0 && s.Files == "" {
		return errors.New("no image to offer")
	}
	if s.Files != "" {
		if st, err := os.Stat(s.Files); err != nil || !st.IsDir() {
			return fmt.Errorf("the installation files folder %s is not a folder", s.Files)
		}
	}
	for _, b := range s.Bundles {
		if !bundleID.MatchString(filepath.Base(b)) {
			return fmt.Errorf("%s: an image's folder is named with letters, digits and . _ , + - only", filepath.Base(b))
		}
		if _, err := readBundle(b); err != nil {
			return err
		}
	}
	s.sessions, s.queue, s.done = map[string]*session{}, make(chan *session, 64), make(chan struct{})
	bind := s.Bind
	if bind == "" {
		bind = "0.0.0.0"
	}
	ports := Ports
	if s.HTTPPort != 0 {
		ports = []int{s.HTTPPort}
	}
	var ln net.Listener
	var err error
	for _, port := range ports { // a developer's Mac may run the NetBoot daemon on 8080: the next free port is taken
		if ln, err = net.Listen("tcp4", net.JoinHostPort(bind, strconv.Itoa(port))); err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("the image server cannot listen on port %d: %w", ports[len(ports)-1], err)
	}
	pc, err := net.ListenPacket("udp4", net.JoinHostPort(bind, strconv.Itoa(s.FindPort)))
	if err != nil {
		ln.Close()
		return fmt.Errorf("the image server cannot answer the search on UDP %d: %w", s.FindPort, err)
	}
	s.mu.Lock()
	s.httpAddr, s.findAddr = ln.Addr().String(), pc.LocalAddr().String()
	s.mu.Unlock()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	srv := &http.Server{Handler: http.HandlerFunc(s.route), ReadHeaderTimeout: 30 * time.Second,
		BaseContext: func(net.Listener) context.Context { return ctx }}
	var wg sync.WaitGroup
	wg.Go(func() { _ = srv.Serve(ln) })
	wg.Go(func() { s.answerSearch(ctx, pc) })
	wg.Go(func() { s.operator(ctx) })
	wg.Go(func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.expire()
			}
		}
	})
	s.logf("serving %d image(s) on http://%s/ (search on UDP %d)", len(s.Bundles), s.httpAddr, s.FindPort)
	select {
	case <-ctx.Done():
	case <-s.done:
		s.logf("one verified install: stopping")
	}
	cancel()
	pc.Close()
	shut, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	_ = srv.Shutdown(shut)
	_ = srv.Close()
	wg.Wait()
	return nil
}

// offered is an offered bundle as it is now: its folder, IMAGE's keys and the sha256 of IMAGE.
type offered struct {
	folder string
	kv     map[string]string
	digest []byte
}

func readBundle(folder string) (offered, error) {
	f, err := os.Open(filepath.Join(folder, "IMAGE"))
	if err != nil {
		return offered{}, fmt.Errorf("%s holds no image: %w", folder, err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<16))
	if err != nil {
		return offered{}, err
	}
	kv := readKV(data)
	if kv["format"] != "ssdstream1" {
		return offered{}, fmt.Errorf("%s is not an ssdstream1 bundle", folder)
	}
	d := sha256.Sum256(data)
	return offered{folder, kv, d[:]}, nil
}

// bundles reads every offered bundle again: a request is answered from what is there now.
func (s *Server) bundles() map[string]offered {
	out := map[string]offered{}
	for _, f := range s.Bundles {
		if b, err := readBundle(f); err == nil {
			out[filepath.Base(f)] = b
		}
	}
	return out
}

func readKV(data []byte) map[string]string {
	kv := map[string]string{}
	for line := range strings.Lines(string(bytes.ToValidUTF8(data, []byte("�")))) {
		if k, v, ok := strings.Cut(strings.TrimRight(line, "\r\n"), "="); ok {
			kv[k] = v
		}
	}
	return kv
}

func body(pairs ...string) []byte {
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		b.WriteString(pairs[i] + "=" + pairs[i+1] + "\n")
	}
	return []byte(b.String())
}

// Code is the six digits both screens show: the first 8 bytes of sha256(label || digest || target's number || server's
// number), as a big-endian number, mod 10^6, as "ddd ddd".
func Code(digest, targetNonce, serverNonce []byte) string {
	h := sha256.New()
	h.Write([]byte(codeLabel))
	h.Write(digest)
	h.Write(targetNonce)
	h.Write(serverNonce)
	n := binary.BigEndian.Uint64(h.Sum(nil)[:8]) % 1_000_000
	return fmt.Sprintf("%03d %03d", n/1000, n%1000)
}

// Commitment is what the server sends before it learns the target's number: sha256(label || server's number).
func Commitment(serverNonce []byte) string {
	h := sha256.Sum256(append([]byte(commitLabel), serverNonce...))
	return hex.EncodeToString(h[:])
}

func (s *Server) setState(x *session, state string) {
	x.state = state
	close(x.changed)
	x.changed = make(chan struct{})
}

// expire ends the requests nobody confirmed in time.
func (s *Server) expire() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for _, x := range s.sessions {
		if (x.state == "new" || x.state == "waiting") && now.Sub(x.created) > pendingTTL {
			s.setState(x, "expired")
			s.logf("REQUEST %s from %s: expired, not confirmed within %d min", x.id[:8], x.client, int(pendingTTL/time.Minute))
		}
	}
}

// operator asks this Mac's user about the waiting requests, oldest first, one at a time.
func (s *Server) operator(ctx context.Context) {
	for {
		var x *session
		select {
		case <-ctx.Done():
			return
		case x = <-s.queue:
		}
		s.mu.Lock()
		if x.state != "waiting" {
			s.mu.Unlock()
			continue
		}
		req := Request{Client: x.client, Model: x.model, Image: x.image, Code: x.code, Bytes: folderBytes(x.folder)}
		deadline := x.created.Add(pendingTTL)
		s.mu.Unlock()
		yes, err := false, errors.New("no one here can answer")
		if s.Confirm != nil {
			actx, stop := context.WithDeadline(ctx, deadline)
			yes, err = s.Confirm(actx, req)
			stop()
		}
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		if x.state == "waiting" {
			if err == nil && yes {
				s.setState(x, "confirmed")
			} else {
				s.setState(x, "refused")
			}
			s.logf("REQUEST %s from %s: %s by this Mac's user", x.id[:8], x.client, x.state)
		}
		s.mu.Unlock()
	}
}

// folderBytes is what the bundle's files hold: what a target reads for a whole install.
func folderBytes(folder string) int64 {
	entries, _ := os.ReadDir(folder)
	var n int64
	for _, e := range entries {
		if bundleFile.MatchString(e.Name()) {
			if info, err := e.Info(); err == nil {
				n += info.Size()
			}
		}
	}
	return n
}

func clientOf(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func reply(w http.ResponseWriter, status int, data []byte) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func form(r *http.Request) (map[string]string, bool) {
	if r.ContentLength > formLimit {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, formLimit+1))
	if err != nil || len(data) > formLimit {
		return nil, false
	}
	return readKV(data), true
}

// route is the HTTP side: /v1/ only, everything else 404 (README.md, "Messages").
func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/v1/"), "/")

	if s.Files != "" {
		switch r.URL.Path {
		case "/size":
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.serveFilesSize(w)
			return

		case "/hao.tar":
			if r.Method != http.MethodGet {
				w.Header().Set("Allow", http.MethodGet)
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.serveKitTar(w)
			return
		}
	}
	if !strings.HasPrefix(r.URL.Path, "/v1/") {
		reply(w, http.StatusNotFound, nil)
		return
	}
	client, get, post := clientOf(r), r.Method == http.MethodGet, r.Method == http.MethodPost
	switch {
	case len(parts) == 1 && parts[0] == "images" && get:
		s.list(w, r.URL.Query().Get("model"))
	case len(parts) == 1 && parts[0] == "request" && post:
		f, _ := form(r)
		s.request(w, client, f["model"], f["image"])
	case len(parts) == 1 && parts[0] == "nonce" && post:
		f, _ := form(r)
		s.nonce(w, client, f["session"], f["nonce"])
	case len(parts) >= 2 && parts[0] == "session":
		s.session(w, r, client, parts[1:])
	default:
		reply(w, http.StatusNotFound, nil)
	}
}

func (s *Server) list(w http.ResponseWriter, model string) {
	var b strings.Builder
	all := s.bundles()
	for _, f := range s.Bundles {
		id := filepath.Base(f)
		x, ok := all[id]
		if !ok || model != "" && x.kv["model"] != "" && x.kv["model"] != model {
			continue
		}
		b.WriteString("id=" + id)
		for _, k := range []string{"name", "model", "macos_version", "macos_build", "size", "data_bytes", "stream_bytes", "created", "commit"} {
			b.WriteString("\t" + k + "=" + x.kv[k])
		}
		b.WriteString("\tdigest=" + hex.EncodeToString(x.digest) + "\n")
	}
	reply(w, http.StatusOK, []byte(b.String()))
}

func (s *Server) request(w http.ResponseWriter, client, model, image string) {
	refuse := func(why string) {
		s.logf("REQUEST from %s for %q refused: %s", client, image, why)
		reply(w, http.StatusConflict, body("error", why))
	}
	x, ok := s.bundles()[image]
	if !ok {
		refuse("no such image")
		return
	}
	if x.kv["model"] != "" && model != x.kv["model"] {
		refuse(fmt.Sprintf("image %s is for %s, not %s", image, x.kv["model"], model))
		return
	}
	var id [16]byte
	_, _ = rand.Read(id[:])
	n := &session{id: hex.EncodeToString(id[:]), client: client, model: model, image: image, folder: x.folder, digest: x.digest,
		state: "new", created: time.Now(), changed: make(chan struct{})}
	_, _ = rand.Read(n.serverNonce[:])
	s.mu.Lock()
	open := 0
	for _, o := range s.sessions {
		if o.client == client && (o.state == "new" || o.state == "waiting") { // one open request per target: a new one replaces it
			s.setState(o, "refused")
		}
		if o.state == "new" || o.state == "waiting" {
			open++
		}
	}
	if open >= pendingMax {
		s.mu.Unlock()
		refuse("too many open requests")
		return
	}
	s.sessions[n.id] = n
	s.mu.Unlock()
	s.logf("REQUEST %s from %s (%s) for %q: commitment sent", n.id[:8], client, model, image)
	reply(w, http.StatusOK, body("session", n.id, "digest", hex.EncodeToString(n.digest), "commit", Commitment(n.serverNonce[:])))
}

func (s *Server) nonce(w http.ResponseWriter, client, id, text string) {
	nonce, err := hex.DecodeString(text)
	s.mu.Lock()
	x := s.sessions[id]
	if err != nil || len(nonce) != 32 || x == nil || x.state != "new" || x.client != client {
		s.mu.Unlock()
		reply(w, http.StatusConflict, body("error", "no such request, or its number was already sent"))
		return
	}
	x.code = Code(x.digest, nonce, x.serverNonce[:])
	s.setState(x, "waiting")
	s.mu.Unlock()
	s.logf("REQUEST %s from %s (%s) for %q (IMAGE sha256 %x...): code %s", x.id[:8], x.client, x.model, x.image, x.digest[:8], x.code)
	select {
	case s.queue <- x:
	default:
		s.mu.Lock()
		s.setState(x, "refused")
		s.mu.Unlock()
	}
	reply(w, http.StatusOK, body("reveal", hex.EncodeToString(x.serverNonce[:])))
}

func (s *Server) session(w http.ResponseWriter, r *http.Request, client string, parts []string) {
	s.mu.Lock()
	x := s.sessions[parts[0]]
	if x == nil || x.client != client {
		s.mu.Unlock()
		reply(w, http.StatusNotFound, nil)
		return
	}
	state, changed := x.state, x.changed
	s.mu.Unlock()
	switch {
	case len(parts) == 1 && r.Method == http.MethodGet:
		wait, _ := strconv.ParseFloat(r.URL.Query().Get("wait"), 64)
		if state == "waiting" && wait > 0 {
			t := time.NewTimer(time.Duration(min(wait, 25) * float64(time.Second)))
			select {
			case <-changed:
			case <-t.C:
			case <-r.Context().Done():
			}
			t.Stop()
			s.mu.Lock()
			state = x.state
			s.mu.Unlock()
		}
		reply(w, http.StatusOK, body("state", state))
	case len(parts) == 2 && parts[1] == "done" && r.Method == http.MethodPost:
		f, _ := form(r)
		s.mu.Lock()
		ok := f["ok"] == "1" && x.state == "confirmed"
		if ok {
			s.setState(x, "done")
		}
		state = x.state
		s.mu.Unlock()
		if ok {
			s.logf("INSTALL %s on %s: verified, %s s", x.id[:8], client, f["seconds"])
			if s.Once {
				s.doneOnce.Do(func() { close(s.done) })
			}
		} else {
			s.logf("INSTALL %s on %s: failed: %s", x.id[:8], client, f["error"])
		}
		reply(w, http.StatusOK, body("state", state))
	case len(parts) == 2 && bundleFile.MatchString(parts[1]) && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		if state != "confirmed" && state != "done" {
			reply(w, http.StatusForbidden, body("error", "not confirmed on the server"))
			return
		}
		s.serveFile(w, r, filepath.Join(x.folder, parts[1]))
	default:
		reply(w, http.StatusNotFound, nil)
	}
}

// serveFile sends a bundle file, whole or the one byte range asked for, counting what it sends.
func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, path string) {
	f, err := os.Open(path)
	if err != nil {
		reply(w, http.StatusNotFound, nil)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		reply(w, http.StatusNotFound, nil)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(&counter{ResponseWriter: w, n: &s.sent}, r, "", time.Time{}, f)
}

func (s *Server) serveFilesSize(w http.ResponseWriter) {
	root := filepath.Clean(s.Files)
	var total int64
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		http.Error(w, "failed to read files folder", http.StatusInternalServerError)
		return
	}
	out := strconv.FormatInt(total, 10) + "\n"
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	_, _ = io.WriteString(w, out)
}

func (s *Server) serveKitTar(w http.ResponseWriter) {
	root := filepath.Clean(s.Files)
	w.Header().Set("Content-Type", "application/x-tar")

	tw := tar.NewWriter(w)
	defer tw.Close()

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		// Normalize tar paths to forward slashes and keep root folder out of entries.
		name := filepath.ToSlash(rel)

		info, err := os.Lstat(path)
		if err != nil {
			return err
		}

		var link string
		if info.Mode()&os.ModeSymlink != 0 {
			link, err = os.Readlink(path)
			if err != nil {
				return err
			}
		}

		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		hdr.Name = name
		if info.IsDir() && !strings.HasSuffix(hdr.Name, "/") {
			hdr.Name += "/"
		}

		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}

		if info.Mode().IsRegular() {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(tw, f)
			closeErr := f.Close()
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
		return nil
	})
	if err != nil {
		// Headers may already be flushed once tar bytes start streaming; log if available.
		s.logf("hao.tar stream error for %s: %v", root, err)
	}
}

// counter counts the body bytes written to a confirmed target.
type counter struct {
	http.ResponseWriter
	n *atomic.Int64
}

func (c *counter) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.n.Add(int64(n))
	return n, err
}

// ReadFrom keeps the response writer's own ReadFrom, which hands a file to the kernel (sendfile) instead of copying it
// through this program, as netboot-server.py does.
func (c *counter) ReadFrom(r io.Reader) (int64, error) {
	if rf, ok := c.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(r)
		c.n.Add(n)
		return n, err
	}
	return io.Copy(struct{ io.Writer }{c}, r)
}

// answerSearch answers "HAOFIND1 MODEL NONCE" with "HAOHERE1 NONCE URL NAME", from the address the target reaches this
// Mac on, when an offered image fits the model.
func (s *Server) answerSearch(ctx context.Context, pc net.PacketConn) {
	name := s.Name
	if name == "" {
		h, _ := os.Hostname()
		name, _, _ = strings.Cut(h, ".")
	}
	buf := make([]byte, 512)
	for ctx.Err() == nil {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		f := strings.Fields(string(buf[:n]))
		if len(f) < 3 || f[0] != find || !nonceText.MatchString(f[2]) {
			continue
		}
		model := f[1]
		fits := s.Files != "" // files-only: the installation files fit every model
		for _, b := range s.bundles() {
			if b.kv["model"] == "" || b.kv["model"] == model {
				fits = true
			}
		}
		if !fits {
			continue
		}
		addr := s.Bind
		if addr == "" || addr == "0.0.0.0" {
			c, err := net.Dial("udp4", from.String()) // our address on the target's route
			if err != nil {
				continue
			}
			addr, _, _ = net.SplitHostPort(c.LocalAddr().String())
			c.Close()
		}
		_, port, _ := net.SplitHostPort(s.Addr())
		msg := fmt.Sprintf("%s %s http://%s/ %s", here, f[2], net.JoinHostPort(addr, port), name)
		if _, err := pc.WriteTo([]byte(msg), from); err == nil {
			s.logf("FIND from %s (%s): answered http://%s/", from, model, net.JoinHostPort(addr, port))
		}
	}
}
