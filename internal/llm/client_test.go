package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChatTextVisionAndDecide(t *testing.T) {
	t.Parallel()
	var seenPaths []string
	var sawDataURL bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test-key" {
			t.Errorf("unexpected auth header: %q", got)
		}
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "data:image/jpeg;base64,") {
			sawDataURL = true
		}
		switch r.URL.Path {
		case "/api/v1/chat/completions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]string{"content": "click B1"}},
				},
				"usage": map[string]int{"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14},
			})
		case "/api/alpha/decisions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"decisions": map[string]any{
					"captcha": map[string]any{"value": false, "probability": 0.02},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient("sk-test-key", srv.URL+"/api/v1")
	ctx := context.Background()

	txt, usage, err := c.ChatText(ctx, "", "sys", "usr")
	if err != nil || txt != "click B1" || usage.TotalTokens != 14 {
		t.Fatalf("ChatText = (%q, %+v, %v)", txt, usage, err)
	}
	vtxt, _, err := c.ChatVision(ctx, "", "sys", "usr", []byte("jpg"))
	if err != nil || vtxt != "click B1" || !sawDataURL {
		t.Fatalf("ChatVision = (%q, err=%v, sawDataURL=%v)", vtxt, err, sawDataURL)
	}
	dec, err := c.Decide(ctx, "", map[string]any{"url": "https://resy.com"}, []DecisionQuestion{
		{ID: "captcha", Type: "noul", Instructions: "Is a captcha visible?"},
	})
	if err != nil || dec["captcha"].Probability != 0.02 {
		t.Fatalf("Decide = (%+v, %v)", dec, err)
	}
	if len(seenPaths) != 3 {
		t.Fatalf("seenPaths = %v", seenPaths)
	}
}
