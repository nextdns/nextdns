package resolver

import (
	"net/http"
	"testing"

	"github.com/nextdns/nextdns/resolver/query"
)

func TestDOHClientInfoUsesSelectedProfile(t *testing.T) {
	const profileID = "abc123"
	const url = "https://resolver.test/" + profileID
	r := DOH{
		GetProfileURL: func(query.Query) (string, string) { return url, profileID },
		ClientInfo: func(_ query.Query, profile string) ClientInfo {
			return ClientInfo{ID: "device-" + profile}
		},
	}
	rt := roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		if got := req.URL.String(); got != url {
			t.Errorf("request URL = %q, want %q", got, url)
		}
		if got := req.Header.Get("X-Device-Id"); got != "device-"+profileID {
			t.Errorf("X-Device-Id = %q, want device-%s", got, profileID)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	if _, _, err := r.resolve(t.Context(), query.Query{}, make([]byte, 512), rt, newRequestLimiter(1)); err != nil {
		t.Fatal(err)
	}
}
