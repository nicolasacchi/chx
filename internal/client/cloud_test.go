package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestCloud_ChangesAreNotRepeatedOn5xx(t *testing.T) {
	cases := []struct {
		method string
		status int
		want   int32
	}{
		{http.MethodPost, 502, 1},
		{http.MethodPatch, 500, 1},
		{http.MethodPost, 429, 2},
		{http.MethodGet, 502, 2},
	}
	for _, tc := range cases {
		t.Run(tc.method+" "+http.StatusText(tc.status), func(t *testing.T) {
			var hits int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if atomic.AddInt32(&hits, 1) == 1 {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(tc.status)
					return
				}
				_, _ = io.WriteString(w, `{"result":{}}`)
			}))
			defer srv.Close()

			c := NewCloudClient("id", "secret", "org", false, 5*time.Second)
			c.baseURL = srv.URL
			_, err := c.Do(context.Background(), tc.method, "/organizations/org/services", map[string]any{"name": "x"})
			if hits != tc.want {
				t.Errorf("%d requests, want %d", hits, tc.want)
			}
			if (err != nil) != (tc.want == 1) {
				t.Errorf("unexpected outcome: %v", err)
			}
		})
	}
}
