//go:build linux || darwin

package reel

import (
	"bytes"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/gzip"
)

func acceptGzip(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd") }

func gunzip(t *testing.T, w *httptest.ResponseRecorder) []byte {
	t.Helper()
	z, e := gzip.NewReader(bytes.NewReader(w.Body.Bytes()))
	if e != nil {
		t.Fatal(e)
	}
	raw, e := io.ReadAll(z)
	if e != nil {
		t.Fatal(e)
	}
	return raw
}

func TestLibraryAcceptsGzip(t *testing.T) {
	for value, want := range map[string]bool{
		"": false, "gzip": true, "GZIP": true, "br, gzip": true, "deflate,gzip;q=0.5": true, "gzip ; q=1.0": true, "gzip;Q=0.001": true,
		"br": false, "identity": false, "*": false, "gzip;q=0": false, "gzip; q=0.000": false, "br, gzip;q=0, *": false,
		"gzip;q=": false, "gzip;q=x": false, "gzip;q=NaN": false, "gzip;q=-1": false, "gzip;q=2": false, "gzip;level=1": false, "xgzip": false,
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Encoding", value)
		if got := libraryAcceptsGzip(r); got != want {
			t.Errorf("%q: %v", value, got)
		}
	}
	split := httptest.NewRequest("GET", "/", nil)
	split.Header["Accept-Encoding"] = []string{"br", "gzip"}
	if !libraryAcceptsGzip(split) {
		t.Error("second header line ignored")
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
		if coded.Header().Get("Content-Encoding") != "gzip" || coded.Body.Len() >= plain.Body.Len() || !bytes.Equal(gunzip(t, coded), plain.Body.Bytes()) {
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

// A browser resumes a partly received asset with a Range request; the parts
// must join into the representation it started with, and only that one.
func TestLibraryAssetRange(t *testing.T) {
	h, s := libraryFixture(t)
	const path = "/assets/player.js"
	for _, accept := range []string{"", "gzip"} {
		get := func(change func(*http.Request)) *httptest.ResponseRecorder {
			return libraryRequest(h, path, func(r *http.Request) {
				r.Header.Set("Accept-Encoding", accept)
				if change != nil {
					change(r)
				}
			})
		}
		full := get(nil)
		body, tag := full.Body.Bytes(), full.Header().Get("ETag")
		rest := get(func(r *http.Request) { r.Header.Set("Range", "bytes=1000-"); r.Header.Set("If-Range", tag) })
		if rest.Code != http.StatusPartialContent || !bytes.Equal(rest.Body.Bytes(), body[1000:]) || rest.Header().Get("Content-Length") != strconv.Itoa(len(body)-1000) || rest.Header().Get("ETag") != tag || rest.Header().Get("Content-Encoding") != accept ||
			rest.Header().Get("Content-Range") != "bytes 1000-"+strconv.Itoa(len(body)-1)+"/"+strconv.Itoa(len(body)) {
			t.Fatal("resume", accept, rest.Code, rest.Header())
		}
		// Another representation's or build's tag restarts with the whole body.
		stale := get(func(r *http.Request) { r.Header.Set("Range", "bytes=1000-"); r.Header.Set("If-Range", `"other"`) })
		if stale.Code != 200 || !bytes.Equal(stale.Body.Bytes(), body) || stale.Header().Get("Content-Length") != strconv.Itoa(len(body)) {
			t.Fatal("stale resume", accept, stale.Code, stale.Header())
		}
		if beyond := get(func(r *http.Request) { r.Header.Set("Range", "bytes=99999999-") }); beyond.Code != http.StatusRequestedRangeNotSatisfiable || beyond.Body.Len() > 200 {
			t.Fatal("range beyond the end", beyond.Code)
		}
	}
	for _, path := range []string{"/", "/api/recordings", "/api/recordings/" + s.ID + "/preview-durable", "/download/" + s.ID} {
		if w := libraryRequest(h, path, func(r *http.Request) { r.Header.Set("Range", "bytes=0-1") }); w.Code != http.StatusForbidden {
			t.Fatal("Range admitted outside the assets", path, w.Code)
		}
	}
}

// compressFixture has a history window and catalog well above
// libraryCompressMin.
func compressFixture(t *testing.T) *visualGUI {
	g := newVisualGUI(t, "recording")
	g.begin(1, 80, 24)
	for i := 0; i < 20; i++ {
		lines := make([]string, 24)
		for n := range lines {
			lines[n] = "line " + strconv.Itoa(i*24+n) + " the quick brown fox jumps over the lazy dog"
		}
		g.view(float64(i), visualGUIText(lines...))
	}
	g.commit(20)
	return g
}

func TestLibraryDynamicCompression(t *testing.T) {
	g := compressFixture(t)
	token := visualPinViewer(t, g, 1)
	history := "/history/" + g.id + "/1/" + token + "/"
	compressed := map[string]bool{}
	for _, path := range []string{"/", "/api/recordings", "/api/recordings/" + g.id, "/api/recordings/" + g.id + "/preview-durable", history + "index", history + "0"} {
		plain := libraryRequest(g.h, path, nil)
		coded := libraryRequest(g.h, path, acceptGzip)
		if plain.Code != 200 || coded.Code != 200 || plain.Header().Get("Content-Encoding") != "" || coded.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(path, plain.Code, coded.Code, coded.Header())
		}
		if plain.Header().Get("Content-Length") != strconv.Itoa(plain.Body.Len()) || coded.Header().Get("Content-Length") != strconv.Itoa(coded.Body.Len()) {
			t.Fatal(path, "length")
		}
		if plain.Body.Len() < libraryCompressMin {
			if coded.Header().Get("Content-Encoding") != "" {
				t.Fatal(path, "small body compressed")
			}
			continue
		}
		compressed[path] = true
		if coded.Header().Get("Content-Encoding") != "gzip" || coded.Header().Get("Vary") != "Accept-Encoding" || plain.Header().Get("Vary") != "Accept-Encoding" || coded.Body.Len() >= plain.Body.Len() {
			t.Fatal(path, coded.Header())
		}
		// The catalog page carries its observation time; the rest is frozen.
		if path != "/" && path != "/api/recordings" && !bytes.Equal(gunzip(t, coded), plain.Body.Bytes()) {
			t.Fatal(path, "bytes differ")
		}
		if path == "/" || strings.HasPrefix(path, history) {
			head := libraryRequest(g.h, path, func(r *http.Request) { acceptGzip(r); r.Method = http.MethodHead })
			if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Encoding") != "gzip" || (path != "/" && head.Header().Get("Content-Length") != coded.Header().Get("Content-Length")) {
				t.Fatal(path, "HEAD", head.Header())
			}
		}
	}
	if !compressed["/"] || !compressed[history+"0"] {
		t.Fatal("fixture bodies too small to test", compressed)
	}
}

// BREACH: a response that can repeat request input is sent as is, however
// large, and so are the original downloads.
func TestLibraryNeverCompressesReflectedInput(t *testing.T) {
	g := compressFixture(t)
	token := visualPinViewer(t, g, 1)
	for _, path := range []string{
		"/?q=guess", "/?q=", "/?sort=oldest", "/?group=none&q=guess",
		"/recordings/" + g.id + "?mode=history&segment=1&at=0&cutoff=" + token,
		"/activity/" + g.id + "?q=guess", "/api/search?q=guess",
	} {
		w := libraryRequest(g.h, path, acceptGzip)
		if w.Header().Get("Content-Encoding") != "" {
			t.Error(path, "compressed")
		}
		if strings.HasPrefix(path, "/?") && (w.Code != 200 || w.Body.Len() < libraryCompressMin) {
			t.Error(path, "does not exercise the rule", w.Code, w.Body.Len())
		}
	}
}

func TestLibraryEncodeKeepsPlainBodies(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	acceptGzip(r)
	noise := make([]byte, 4096)
	if _, e := rand.Read(noise); e != nil {
		t.Fatal(e)
	}
	for name, raw := range map[string][]byte{"empty": {}, "tiny": bytes.Repeat([]byte("a"), libraryCompressMin-1), "incompressible": noise} {
		w := httptest.NewRecorder()
		if body := libraryEncode(w, r, raw); !bytes.Equal(body, raw) || w.Header().Get("Content-Encoding") != "" || w.Header().Get("Content-Length") != strconv.Itoa(len(raw)) {
			t.Error(name, w.Header())
		}
	}
}

// The dense window is what a slow link could not carry before its deadline.
// Counts bytes, not time.
func TestLibraryCompressionRatio(t *testing.T) {
	var cast bytes.Buffer
	for i := 0; i < 20000; i++ {
		cast.WriteString(`[0.05,"o","\u001b[38;5;` + strconv.Itoa(i%256) + `mline ` + strconv.Itoa(i) + ` the quick brown fox jumps over the lazy dog\r\n"]` + "\n")
	}
	r := httptest.NewRequest("GET", "/history/x", nil)
	acceptGzip(r)
	if body := libraryEncode(httptest.NewRecorder(), r, cast.Bytes()); len(body) > cast.Len()/8 {
		t.Fatalf("window: %d of %d bytes", len(body), cast.Len())
	}
	h, _ := libraryFixture(t)
	plain, coded := 0, 0
	for _, path := range []string{"/assets/player.js", "/assets/DejaVuSansMono.ttf", "/assets/app.css", "/assets/player.css"} {
		plain += libraryRequest(h, path, nil).Body.Len()
		coded += libraryRequest(h, path, acceptGzip).Body.Len()
	}
	if coded > plain/2 {
		t.Fatalf("assets: %d of %d bytes", coded, plain)
	}
}
