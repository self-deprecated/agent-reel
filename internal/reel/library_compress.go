package reel

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/klauspost/compress/gzip"
)

// libraryCompressMin is the smallest body worth compressing: anything below
// it already fits in about one packet.
const libraryCompressMin = 1024

// libraryAcceptsGzip reports whether Accept-Encoding names gzip with a
// non-zero quality. A bare "*" or a malformed quality gets the plain bytes.
func libraryAcceptsGzip(r *http.Request) bool {
	for _, value := range r.Header.Values("Accept-Encoding") {
		for _, item := range strings.Split(value, ",") {
			name, params, _ := strings.Cut(item, ";")
			if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
				continue
			}
			if strings.TrimSpace(params) == "" {
				return true
			}
			key, weight, _ := strings.Cut(params, "=")
			q, e := strconv.ParseFloat(strings.TrimSpace(weight), 64)
			return e == nil && strings.EqualFold(strings.TrimSpace(key), "q") && q > 0 && q <= 1
		}
	}
	return false
}

// libraryGzipWriters reuses the fast writers of dynamic bodies. The handler
// permits bound how many are in use at once.
var libraryGzipWriters = sync.Pool{New: func() any {
	z, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return z
}}

// libraryEncode picks the bytes to send for a complete in-memory body, gzip
// when the client accepts it and it is smaller, and sets the headers that
// describe them, Content-Length included.
//
// A response to a request with a query is never compressed. Those pages can
// repeat request input (the catalog's q) next to private content, and the
// compressed length would then tell whoever chose the input how much of it the
// content matches (BREACH). Without a query only the validated path is left.
func libraryEncode(w http.ResponseWriter, r *http.Request, raw []byte) []byte {
	body := raw
	if len(raw) >= libraryCompressMin && r.URL.RawQuery == "" {
		w.Header().Add("Vary", "Accept-Encoding")
		if libraryAcceptsGzip(r) {
			var b bytes.Buffer
			z := libraryGzipWriters.Get().(*gzip.Writer)
			z.Reset(&b)
			_, e := z.Write(raw)
			if ce := z.Close(); e == nil {
				e = ce
			}
			z.Reset(io.Discard)
			libraryGzipWriters.Put(z)
			if e == nil && b.Len() < len(raw) {
				w.Header().Set("Content-Encoding", "gzip")
				body = b.Bytes()
			}
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	return body
}

// libraryAssetGzips holds a func() []byte per embedded file: its gzip form,
// made on the first request that accepts it and kept for the life of the
// process, or nil when gzip does not make the file smaller.
var libraryAssetGzips sync.Map

func libraryAssetGzip(file string, raw []byte) []byte {
	encode, _ := libraryAssetGzips.LoadOrStore(file, sync.OnceValue(func() []byte {
		var b bytes.Buffer
		z, e := gzip.NewWriterLevel(&b, gzip.BestCompression)
		if e == nil {
			_, e = z.Write(raw)
		}
		if e == nil {
			e = z.Close()
		}
		if e != nil || b.Len() >= len(raw) {
			return nil
		}
		return b.Bytes()
	}))
	return encode.(func() []byte)()
}
