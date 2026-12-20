package bridge

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"maunium.net/go/mautrix"
)

func TestReplenishBotKeys(t *testing.T) {
	for _, count := range []int{0, 47, 50, 500} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/_matrix/client/v3/keys/upload" {
					t.Error("unexpected path")
				}
				fmt.Fprintf(w, `{"one_time_key_counts":{"signed_curve25519":%d}}`, count)
			}))
			defer server.Close()
			client, err := mautrix.NewClient(server.URL, "@maxbot:example.org", "test")
			if err != nil {
				t.Fatal(err)
			}
			called := false
			err = replenishIfLow(t.Context(), client, 50, func(ctx context.Context, current int) error {
				called = true
				if current != count {
					t.Fatal("did not preserve server count")
				}
				return nil
			})
			if err != nil || called != (count < 50) {
				t.Fatalf("called=%v err=%v", called, err)
			}
		})
	}
}
