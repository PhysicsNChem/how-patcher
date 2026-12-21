package netboot

import (
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func (s *Server) files(w http.ResponseWriter, r *http.Request, client string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		reply(w, http.StatusMethodNotAllowed, nil)
		return
	}
	if s.Allow != nil && !s.Allow(client) {
		reply(w, http.StatusForbidden, nil)
		return
	}
	if s.Files == "" {
		reply(w, http.StatusNotFound, nil)
		return
	}
	rel, err := url.PathUnescape(strings.TrimPrefix(r.URL.Path, "/files/"))
	if err != nil || !safeRel(rel) {
		reply(w, http.StatusNotFound, nil)
		return
	}
	root, err := os.OpenRoot(s.Files)
	if err != nil {
		reply(w, http.StatusNotFound, nil)
		return
	}
	defer root.Close()
	f, err := root.Open(rel)
	if err != nil {
		reply(w, http.StatusNotFound, nil)
		return
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		reply(w, http.StatusNotFound, nil)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(&counter{ResponseWriter: w, n: &s.sent}, r, "", time.Time{}, f)
}

// safeRel is a path inside the folder with no empty part and no part that starts with a dot (no listings, no hidden
// names, no way up).
func safeRel(rel string) bool {
	if rel == "" || !fs.ValidPath(rel) {
		return false
	}
	for part := range strings.SplitSeq(rel, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}
