package control

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestDecodeJSON_Cases(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantOK   bool
		wantCode int
		wantErr  string
	}{
		{"Valid", `{"paths":["a"]}`, true, 200, ""},
		{"Empty", ``, false, 400, CodeBadRequest},
		{"Malformed", `{"paths":`, false, 400, CodeBadRequest},
		{"TrailingData", `{"paths":[]} {}`, false, 400, CodeBadRequest},
		{"TooLarge", `{"paths":["` + strings.Repeat("a", maxBodyBytes) + `"]}`, false, 413, CodeBodyTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got struct{ Paths []string }
			ok := true
			srv, c, _ := startServer(t, nil)
			if err := srv.Handle(http.MethodPost, "/v1/dec", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ok = DecodeJSON(w, r, &got); ok {
					WriteJSON(w, 200, got)
				}
			})); err != nil {
				t.Fatal(err)
			}
			resp, err := c.Post("http://agent/v1/dec", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			if ok != tc.wantOK || resp.StatusCode != tc.wantCode {
				t.Fatalf("ok=%v code=%d body=%s", ok, resp.StatusCode, b)
			}
			if tc.wantErr != "" && !strings.Contains(string(b), `"code":"`+tc.wantErr+`"`) {
				t.Errorf("body = %s", b)
			}
		})
	}
}
