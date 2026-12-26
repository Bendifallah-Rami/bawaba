package proxy

import "github.com/Bendifallah-Rami/bawaba/internal/cache"

// recorder keeps a copy of what we send, for the cache. A nil recorder does
// nothing.
type recorder struct {
	data   []byte
	tooBig bool
}

func (r *recorder) add(data []byte) {
	if r == nil || r.tooBig {
		return
	}
	if len(r.data)+len(data) > cache.MaxBytes {
		r.data, r.tooBig = nil, true
		return
	}
	r.data = append(r.data, data...)
}

// result returns the recorded answer, or nil if there is none.
func (r *recorder) result(contentType string) *cache.Answer {
	if r == nil || r.tooBig {
		return nil
	}
	return &cache.Answer{ContentType: contentType, Body: r.data}
}
