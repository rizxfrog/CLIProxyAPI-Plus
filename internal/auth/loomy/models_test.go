package loomy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLoomyFetchModelsRejectsInvalidCatalogues(t *testing.T) {
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("catalogue followed a redirect")
	}))
	defer redirect.Close()
	for _, tc := range []struct {
		status int
		body   string
	}{
		{401, `{"code":"000000","data":[{"id":"invalid"}]}`},
		{307, `{"code":"000000","data":[]}`},
		{200, `{"code":"000000"}`},
		{200, `{"code":"000000","data":null}`},
		{200, `{"object":"list","data":{}}`},
		{200, `{"data":[{"type":"image"}]}`},
		{200, `{"error":{"message":"unauthorized"},"data":[]}`},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", redirect.URL)
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		client := NewClientWithBaseURLs(nil, "", server.URL, server.URL).WithHTTPClient(server.Client())
		_, err := client.FetchModels(context.Background(), "session")
		server.Close()
		if err == nil {
			t.Errorf("accepted %d %s", tc.status, tc.body)
		}
	}
}
