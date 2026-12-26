package reel

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// libraryCompressMin is the smallest body worth compressing: anything below
// it already fits in about one packet.
const libraryCompressMin = 1024

// libraryWantsGzip reports whether this response may be sent as gzip, and
// marks it as varying by encoding when its route is compressible at all.
//
// Only the fixed embedded assets and the frozen history index and windows
// are. They take no query and repeat nothing the requester can choose, so
// their compressed length reveals nothing about a guess (BREACH). Every other
// response is sent as is, even if a handler asks here by mistake.
func libraryWantsGzip(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.RawQuery != "" || !libraryPublicAsset(r.URL.Path) && !strings.HasPrefix(r.URL.Path, "/history/") {
		return false
	}
	w.Header().Set("Vary", "Accept-Encoding")
	return libraryAcceptsGzip(r.Header.Values("Accept-Encoding"))
}

// libraryAcceptsGzip reports whether an Accept-Encoding list names gzip with
// a non-zero quality. A bare "*" or a malformed quality gets the plain bytes.
func libraryAcceptsGzip(values []string) bool {
	for _, value := range values {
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

// libraryGzip returns raw's gzip form, or nil when raw is better sent as is:
// it is tiny, gzip does not make it smaller, or compressing failed.
func libraryGzip(z *gzip.Writer, raw []byte) []byte {
	if len(raw) < libraryCompressMin {
		return nil
	}
	var b bytes.Buffer
	z.Reset(&b)
	_, e := z.Write(raw)
	if ce := z.Close(); e != nil || ce != nil || b.Len() >= len(raw) {
		return nil
	}
	return b.Bytes()
}

// libraryHistoryWriters reuses the fast writers of history bodies. The handler
// permits bound how many are in use at once.
var libraryHistoryWriters = sync.Pool{New: func() any {
	z, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
	return z
}}

func libraryHistoryGzip(raw []byte) []byte {
	z := libraryHistoryWriters.Get().(*gzip.Writer)
	body := libraryGzip(z, raw)
	z.Reset(io.Discard)
	libraryHistoryWriters.Put(z)
	return body
}

// libraryAssetGzips holds a func() []byte per embedded file: libraryGzip of
// its fixed bytes, made on the first request that accepts it and kept for the
// life of the process.
var libraryAssetGzips sync.Map

func libraryAssetGzip(file string, raw []byte) []byte {
	encode, _ := libraryAssetGzips.LoadOrStore(file, sync.OnceValue(func() []byte {
		return libraryGzip(gzip.NewWriter(io.Discard), raw)
	}))
	return encode.(func() []byte)()
}
