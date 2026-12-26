//go:build linux || darwin

package reel

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func acceptGzip(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd") }

func gunzip(t *testing.T, coded []byte) []byte {
	t.Helper()
	z, e := gzip.NewReader(bytes.NewReader(coded))
	if e != nil {
		t.Fatal(e)
	}
	raw, e := io.ReadAll(z)
	if e != nil {
		t.Fatal(e)
	}
	return raw
}

// compressFixture is a recording whose history window is well above
// libraryCompressMin, its pinned token and its history route prefix.
func compressFixture(t *testing.T) (*visualGUI, string) {
	t.Helper()
	g := newVisualGUI(t, "recording")
	g.begin(1, 80, 24)
	for i := 0; i < 90; i++ {
		lines := make([]string, 24)
		for n := range lines {
			lines[n] = "line " + strconv.Itoa(i*24+n) + " the quick brown fox jumps over the lazy dog"
		}
		g.view(float64(i), visualGUIText(lines...))
	}
	g.commit(90)
	return g, "/history/" + g.id + "/1/" + visualPinViewer(t, g, 1) + "/"
}

func TestLibraryAcceptsGzip(t *testing.T) {
	for value, want := range map[string]bool{
		"": false, "gzip": true, "GZIP": true, "br, gzip": true, "deflate,gzip;q=0.5": true, "gzip ; q=1.0": true, "gzip;Q=0.001": true,
		"br": false, "identity": false, "*": false, "gzip;q=0": false, "gzip; q=0.000": false, "br, gzip;q=0, *": false,
		"gzip;q=": false, "gzip;q=x": false, "gzip;q=NaN": false, "gzip;q=-1": false, "gzip;q=2": false, "gzip;level=1": false, "xgzip": false,
	} {
		if got := libraryAcceptsGzip([]string{value}); got != want {
			t.Errorf("%q: %v", value, got)
		}
	}
	if !libraryAcceptsGzip([]string{"br", "gzip"}) || libraryAcceptsGzip(nil) {
		t.Error("header lines")
	}
}

func TestLibraryGzipKeepsPlainBodies(t *testing.T) {
	noise := make([]byte, 4096)
	if _, e := rand.Read(noise); e != nil {
		t.Fatal(e)
	}
	for name, raw := range map[string][]byte{"empty": {}, "tiny": bytes.Repeat([]byte("a"), libraryCompressMin-1), "incompressible": noise} {
		if body := libraryHistoryGzip(raw); body != nil {
			t.Error(name, "compressed", len(body))
		}
	}
}

func TestLibraryAssetCompression(t *testing.T) {
	h, _ := libraryFixture(t)
	for path := range libraryAssets {
		plain := libraryRequest(h, path, nil)
		coded := libraryRequest(h, path, acceptGzip)
		if plain.Header().Get("Content-Encoding") != "" || coded.Header().Get("Content-Length") != strconv.Itoa(coded.Body.Len()) {
			t.Fatal(path, plain.Header(), coded.Header())
		}
		if plain.Body.Len() < libraryCompressMin {
			if coded.Header().Get("Content-Encoding") != "" || !bytes.Equal(coded.Body.Bytes(), plain.Body.Bytes()) {
				t.Fatal(path, "small asset compressed")
			}
			continue
		}
		if coded.Header().Get("Content-Encoding") != "gzip" || coded.Body.Len() >= plain.Body.Len() || !bytes.Equal(gunzip(t, coded.Body.Bytes()), plain.Body.Bytes()) {
			t.Fatal(path, "gzip form", coded.Header())
		}
		tag, plainTag := coded.Header().Get("ETag"), plain.Header().Get("ETag")
		if tag == plainTag || plain.Header().Get("Vary") != "Accept-Encoding" || coded.Header().Get("Vary") != "Accept-Encoding" || coded.Header().Get("Content-Type") != plain.Header().Get("Content-Type") {
			t.Fatal(path, "representation headers", coded.Header())
		}
		head := libraryRequest(h, path, func(r *http.Request) { acceptGzip(r); r.Method = http.MethodHead })
		if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Encoding") != "gzip" || head.Header().Get("Content-Length") != coded.Header().Get("Content-Length") || head.Header().Get("ETag") != tag {
			t.Fatal(path, "HEAD", head.Header())
		}
		// Each representation revalidates with its own tag only.
		for _, c := range []struct {
			gzip   bool
			tag    string
			status int
		}{{true, tag, 304}, {true, plainTag, 200}, {false, plainTag, 304}, {false, tag, 200}} {
			w := libraryRequest(h, path, func(r *http.Request) {
				if c.gzip {
					acceptGzip(r)
				}
				r.Header.Set("If-None-Match", c.tag)
			})
			if w.Code != c.status || w.Header().Get("Vary") != "Accept-Encoding" || (c.status == 304 && (w.Body.Len() != 0 || w.Header().Get("ETag") != c.tag || w.Header().Get("Content-Encoding") != "")) {
				t.Fatal(path, "revalidation", c, w.Code, w.Header())
			}
		}
	}
	// The gzip form is made once per process, not per request.
	spec := libraryAssets["/assets/player.js"]
	raw, e := libraryWeb.ReadFile(spec.file)
	if e != nil {
		t.Fatal(e)
	}
	if first, again := libraryAssetGzip(spec.file, raw), libraryAssetGzip(spec.file, raw); &first[0] != &again[0] {
		t.Fatal("asset compressed twice")
	}
}

// Many viewers read different windows at once through the shared writers;
// each must get exactly the plain route's bytes.
func TestLibraryHistoryCompression(t *testing.T) {
	g, history := compressFixture(t)
	plain := map[string][]byte{}
	for _, name := range []string{"index", "0", "1"} {
		w := libraryRequest(g.h, history+name, nil)
		if w.Code != 200 || w.Header().Get("Content-Encoding") != "" || w.Header().Get("Vary") != "Accept-Encoding" {
			t.Fatal(name, w.Code, w.Header())
		}
		plain[name] = w.Body.Bytes()
	}
	if len(plain["0"]) < 4*libraryCompressMin || len(plain["1"]) < 4*libraryCompressMin {
		t.Fatal("windows too small to test")
	}
	var wait sync.WaitGroup
	for worker := range 4 {
		wait.Go(func() {
			for i := range 20 {
				name := []string{"index", "0", "1"}[(worker+i)%3]
				w := libraryRequest(g.h, history+name, acceptGzip)
				body := w.Body.Bytes()
				if w.Header().Get("Content-Encoding") == "gzip" {
					if z, e := gzip.NewReader(bytes.NewReader(body)); e == nil {
						body, _ = io.ReadAll(z)
					}
				} else if name != "index" {
					t.Error(name, "not compressed")
				}
				if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) || !bytes.Equal(body, plain[name]) {
					t.Error(name, "differs from the plain route", w.Code, w.Header())
				}
			}
		})
	}
	wait.Wait()
	head := libraryRequest(g.h, history+"0", func(r *http.Request) { acceptGzip(r); r.Method = http.MethodHead })
	if full := libraryRequest(g.h, history+"0", acceptGzip); head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Encoding") != "gzip" || head.Header().Get("Content-Length") != full.Header().Get("Content-Length") {
		t.Fatal("HEAD", head.Header())
	}
}

// libraryRouteKinds are the route kinds the package's code names: every
// string that is assigned to, compared with or switched on route.kind.
func libraryRouteKinds(t *testing.T) map[string]bool {
	t.Helper()
	kinds := map[string]bool{}
	isKind := func(e ast.Expr) bool {
		s, ok := e.(*ast.SelectorExpr)
		if !ok || s.Sel.Name != "kind" {
			return false
		}
		x, ok := s.X.(*ast.Ident)
		return ok && x.Name == "route"
	}
	add := func(e ast.Expr) {
		if lit, ok := e.(*ast.BasicLit); ok && lit.Kind == token.STRING {
			if s, e := strconv.Unquote(lit.Value); e == nil {
				kinds[s] = true
			}
		}
	}
	entries, e := os.ReadDir(".")
	if e != nil {
		t.Fatal(e)
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, e := parser.ParseFile(token.NewFileSet(), entry.Name(), nil, 0)
		if e != nil {
			t.Fatal(e)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for i, left := range n.Lhs {
					if isKind(left) && len(n.Rhs) == len(n.Lhs) {
						add(n.Rhs[i])
					}
				}
			case *ast.BinaryExpr:
				if isKind(n.X) {
					add(n.Y)
				}
			case *ast.SwitchStmt:
				if n.Tag != nil && isKind(n.Tag) {
					for _, c := range n.Body.List {
						for _, e := range c.(*ast.CaseClause).List {
							add(e)
						}
					}
				}
			case *ast.BasicLit:
				// Only library_compress.go's two callers may announce gzip.
				if n.Value == `"Content-Encoding"` && entry.Name() != "library_web.go" && entry.Name() != "library_history_binding.go" {
					t.Errorf("%s sets or reads Content-Encoding: classify its route here", entry.Name())
				}
			}
			return true
		})
	}
	return kinds
}

// BREACH: a compressed length reveals content only next to something the
// requester chooses. Every route is classified here (a new one fails until it
// is), only the listed ones are ever compressed, and those repeat nothing of
// the request.
func TestLibraryCompressedRoutesReflectNothing(t *testing.T) {
	g, history := compressFixture(t)
	api := "/api/recordings/" + g.id
	const canary = "cAnArY7391"
	routes := map[string]struct {
		compressed bool
		paths      []string
	}{
		"asset":          {true, slices.Collect(maps.Keys(libraryAssets))},
		"history-index":  {true, []string{history + "index"}},
		"history-window": {true, []string{history + "0", history + "1"}},

		"root":            {false, []string{"/", "/?q=" + canary, "/?sort=oldest&group=none"}},
		"viewer":          {false, []string{"/recordings/" + g.id, "/recordings/" + g.id + "?mode=live", "/recordings/" + g.id + "?mode=history&segment=1&at=1&cutoff=" + strings.Split(history, "/")[4]}},
		"player":          {false, []string{"/player/" + g.id + "?mode=live&segment=1", "/player/" + g.id + "?mode=live&segment=1&still=1", "/player/" + g.id + "?segment=1&cutoff=" + strings.Split(history, "/")[4]}},
		"marks-page":      {false, []string{"/marks/" + g.id}},
		"activity-page":   {false, []string{"/activity/" + g.id, "/activity/" + g.id + "?q=" + canary}},
		"exports":         {false, []string{"/exports", "/exports/new?recording=" + g.id, "/api/exports", "/exports/" + g.id, "/exports/" + g.id + "/download"}},
		"download":        {false, []string{"/download/" + g.id}},
		"search":          {false, []string{"/api/search?q=" + canary}},
		"list":            {false, []string{"/api/recordings", "/api/recordings?limit=5"}},
		"detail":          {false, []string{api}},
		"summary":         {false, []string{api + "/summary"}},
		"links":           {false, []string{api + "/links"}},
		"link-asset":      {false, []string{api + "/links/" + canary + "/asset"}},
		"activity":        {false, []string{api + "/activity"}},
		"marks":           {false, []string{api + "/marks", api + "/marks?limit=5"}},
		"mark-post":       {false, []string{api + "/marks?label=" + canary}},
		"keys":            {false, []string{api + "/keys?segment=1"}},
		"live":            {false, []string{api + "/segments/1/live"}},
		"preview":         {false, []string{api + "/segments/1/preview"}},
		"preview-current": {false, []string{api + "/preview-current"}},
		"preview-durable": {false, []string{api + "/preview-durable"}},
		"preview-at":      {false, []string{api + "/preview-at?segment=1&at=1"}},
		"sidecar-frame":   {false, []string{api + "/sidecar-frame"}},
	}
	named := libraryRouteKinds(t)
	for kind := range named {
		if _, ok := routes[kind]; !ok {
			t.Errorf("route kind %q is not classified: add it here, uncompressed unless it repeats nothing of the request", kind)
		}
	}
	for kind := range routes {
		if !named[kind] {
			t.Errorf("route kind %q no longer exists", kind)
		}
	}
	// Everything a requester or a page that makes a browser request can set.
	hostile := func(r *http.Request) {
		acceptGzip(r)
		r.Host = "localhost:43210"
		for _, name := range []string{"Referer", "Origin", "Cookie", "User-Agent", "Accept", "Accept-Language", "Authorization", "If-Match", "If-Modified-Since", "Sec-Fetch-Site", "X-Requested-With", "Content-Type", "Via", "X-" + canary} {
			r.Header.Set(name, "http://"+canary+"/")
		}
	}
	for kind, route := range routes {
		for _, path := range route.paths {
			methods := []string{http.MethodGet, http.MethodHead}
			if kind == "mark-post" {
				methods = []string{http.MethodPost}
			}
			for _, method := range methods {
				w := libraryRequest(g.h, path, func(r *http.Request) { hostile(r); r.Method = method })
				if !route.compressed {
					if w.Header().Get("Content-Encoding") != "" || w.Header().Get("Vary") != "" || bytes.HasPrefix(w.Body.Bytes(), []byte{0x1f, 0x8b}) {
						t.Errorf("%s %s: compressed: %d %v", method, path, w.Code, w.Header())
					}
				} else if w.Code != 200 || w.Header().Get("Vary") != "Accept-Encoding" {
					t.Errorf("%s %s: %d %v", method, path, w.Code, w.Header())
				}
			}
			if !route.compressed {
				continue
			}
			plain := libraryRequest(g.h, path, nil).Body.Bytes()
			w := libraryRequest(g.h, path, hostile)
			body := w.Body.Bytes()
			if w.Header().Get("Content-Encoding") == "gzip" {
				body = gunzip(t, body)
			}
			if !bytes.Equal(body, plain) {
				t.Errorf("%s: the response depends on request headers", path)
			}
			for name, values := range w.Header() {
				if strings.Contains(name+strings.Join(values, ""), canary) {
					t.Errorf("%s: header %s repeats the request", path, name)
				}
			}
			// The path's own parts are an exact match or a refusal, and a
			// refusal is plain: there is no guess to measure.
			other := strings.Replace(path, "/1/", "/2/", 1)
			for _, change := range []string{path + "?q=" + canary, path + "?", path + canary, path + "/" + canary, other + canary} {
				if w := libraryRequest(g.h, change, hostile); w.Code == 200 || w.Header().Get("Content-Encoding") != "" || strings.Contains(w.Body.String(), canary) {
					t.Errorf("%s: %d %v", change, w.Code, w.Header())
				}
			}
		}
	}
	for _, bad := range []string{strings.Repeat("0", 32), strings.Repeat("f", 32)} {
		if w := libraryRequest(g.h, "/history/"+g.id+"/1/"+bad+"/0", hostile); w.Code != http.StatusGone || w.Header().Get("Content-Encoding") != "" {
			t.Error("unknown token", w.Code, w.Header())
		}
	}
	// A handler that asks for gzip on any other route is refused it.
	for _, path := range []string{"/", "/recordings/" + g.id, "/api/recordings", "/assets/", "/historyx", "/assets/player.js?q=x", history + "0?q=x"} {
		w, r := httptest.NewRecorder(), httptest.NewRequest("GET", path, nil)
		acceptGzip(r)
		if libraryWantsGzip(w, r) || len(w.Header()) != 0 {
			t.Error(path, "may be compressed")
		}
	}
}

// Whatever a proxy in between does to the encoding, a client gets the right
// bytes in an encoding it accepts, on the first request and on revalidation.
func TestLibraryCompressionThroughProxies(t *testing.T) {
	g, history := compressFixture(t)
	server := httptest.NewUnstartedServer(nil)
	access, e := newLibraryAccess(server.Listener.Addr().String(), libraryAccessConfig{})
	if e != nil {
		t.Fatal(e)
	}
	g.h.access = access
	server.Config.Handler = g.h
	server.Start()
	defer server.Close()
	upstream, _ := url.Parse(server.URL)
	gzipBody := func(raw []byte) []byte {
		var b bytes.Buffer
		z := gzip.NewWriter(&b)
		_, _ = z.Write(raw)
		_ = z.Close()
		return b.Bytes()
	}
	replace := func(res *http.Response, body []byte) {
		res.Body = io.NopCloser(bytes.NewReader(body))
		res.ContentLength = int64(len(body))
		res.Header.Set("Content-Length", strconv.Itoa(len(body)))
	}
	type stored struct {
		header http.Header
		body   []byte
	}
	cache := map[string]stored{}
	proxies := map[string]*httputil.ReverseProxy{
		// Tailscale Serve: headers pass through untouched.
		"pass": {Transport: &http.Transport{DisableCompression: true}},
		"strips Accept-Encoding": {Transport: &http.Transport{DisableCompression: true}, Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.Header.Del("Accept-Encoding")
		}},
		// Go's transport asks for gzip itself and decodes it for the client,
		// leaving the gzip form's ETag on the plain body.
		"asks for gzip and decodes": {Transport: &http.Transport{}, Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.Header.Del("Accept-Encoding")
		}},
		"compresses plain responses": {Transport: &http.Transport{DisableCompression: true}, Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.Header.Del("Accept-Encoding")
		}, ModifyResponse: func(res *http.Response) error {
			if res.StatusCode != 200 || !libraryAcceptsGzip([]string{res.Request.Header.Get("X-Client-Accept")}) {
				return nil
			}
			raw, e := io.ReadAll(res.Body)
			replace(res, gzipBody(raw))
			res.Header.Set("Content-Encoding", "gzip")
			if tag := res.Header.Get("ETag"); tag != "" {
				res.Header.Set("ETag", "W/"+tag)
			}
			return e
		}},
		// A shared cache that ignores Vary: it revalidates its one stored copy
		// for every client and answers from it on a 304.
		"caches ignoring Vary": {Transport: &http.Transport{DisableCompression: true}, Rewrite: func(p *httputil.ProxyRequest) {
			p.Out.Header.Del("If-None-Match")
			if s, ok := cache[p.In.URL.Path]; ok {
				p.Out.Header.Set("If-None-Match", s.header.Get("ETag"))
			}
		}, ModifyResponse: func(res *http.Response) error {
			path := res.Request.URL.Path
			if s, ok := cache[path]; ok && res.StatusCode == 304 {
				res.StatusCode, res.Status, res.Header = 200, "200 OK", s.header.Clone()
				replace(res, s.body)
				return nil
			}
			raw, e := io.ReadAll(res.Body)
			replace(res, raw)
			if res.Header.Get("Cache-Control") != "no-store" {
				cache[path] = stored{res.Header.Clone(), raw}
			}
			return e
		}},
	}
	for name, proxy := range proxies {
		rewrite := proxy.Rewrite
		proxy.Rewrite = func(p *httputil.ProxyRequest) {
			p.SetURL(upstream)
			p.Out.Header.Set("X-Client-Accept", p.In.Header.Get("Accept-Encoding"))
			if rewrite != nil {
				rewrite(p)
			}
		}
		front := httptest.NewServer(proxy)
		client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
		get := func(path, accept, tag string) (*http.Response, []byte) {
			r, _ := http.NewRequest("GET", front.URL+path, nil)
			if accept != "" {
				r.Header.Set("Accept-Encoding", accept)
			}
			if tag != "" {
				r.Header.Set("If-None-Match", tag)
			}
			res, e := client.Do(r)
			if e != nil {
				t.Fatal(name, path, e)
			}
			defer res.Body.Close()
			body, e := io.ReadAll(res.Body)
			if e != nil || res.StatusCode != 200 && res.StatusCode != 304 {
				t.Fatal(name, path, res.StatusCode, e)
			}
			if res.Header.Get("Content-Encoding") == "gzip" {
				if accept != "gzip" {
					t.Errorf("%s: %s: gzip for a client that did not accept it", name, path)
				}
				if res.StatusCode == 200 {
					body = gunzip(t, body)
				}
			}
			return res, body
		}
		for _, path := range []string{"/assets/player.js", "/assets/DejaVuSansMono.ttf", "/assets/favicon.svg", history + "0", history + "index"} {
			want := libraryRequestAt(g.h, server.Listener.Addr().String(), path).Body.Bytes()
			tags := []string{""}
			for _, accept := range []string{"gzip", "", "gzip", ""} {
				// Also revalidate with a tag the other kind of client stored.
				for _, tag := range tags {
					res, body := get(path, accept, tag)
					if res.StatusCode == 200 && !bytes.Equal(body, want) {
						t.Errorf("%s: %s accept=%q tag=%q: wrong bytes", name, path, accept, tag)
					}
					if tag := res.Header.Get("ETag"); tag != "" && !slices.Contains(tags, tag) {
						tags = append(tags, tag)
					}
				}
			}
		}
		client.CloseIdleConnections()
		front.Close()
	}
}

// libraryRequestAt is a plain libraryRequest to a handler bound to host.
func libraryRequestAt(h *libraryHandler, host, path string) *httptest.ResponseRecorder {
	return libraryRequest(h, path, func(r *http.Request) { r.Host = host })
}

// What a slow link has to carry. Counts bytes, not time.
func TestLibraryCompressionRatio(t *testing.T) {
	g, history := compressFixture(t)
	size := func(change func(*http.Request), paths ...string) (n int) {
		for _, path := range paths {
			n += libraryRequest(g.h, path, change).Body.Len()
		}
		return n
	}
	if plain, coded := size(nil, history+"0"), size(acceptGzip, history+"0"); coded > plain/8 {
		t.Errorf("window: %d of %d bytes", coded, plain)
	}
	// A catalog preview gives up after 6 s; at 400 kbps that is 300 KB, of
	// which the 350 KB player.js must leave ample room.
	if coded := size(acceptGzip, "/assets/player.js"); coded > 100<<10 {
		t.Errorf("player.js: %d bytes", coded)
	}
}
