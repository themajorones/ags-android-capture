package bridge

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestADBRejectsUntrustedOriginsBeforeUpgrade(t *testing.T) {
	server := New(Config{
		AllowedOrigins: []string{"*"},
		ADBOrigins:     []string{"*", "https://ags.example.com", "http://ags.example.com"},
	})
	for _, origin := range []string{"", "null", "*", "https://other.example.com", "http://ags.example.com"} {
		request := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/v1/adb", nil)
		request.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		server.ADB(response, request)
		if response.Code != http.StatusForbidden {
			t.Errorf("origin %q received %d, want 403", origin, response.Code)
		}
	}
}
