package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestLoginWithKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/summary" || r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, `{"workspace":{"name":"Test fleet"}}`)
	}))
	defer server.Close()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("ORMO_API_KEY", "test-key")
	t.Setenv("ORMO_API_URL", server.URL)
	config, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(config, "ormo", "credentials.json")
	if err := login(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("environment login wrote credentials")
	}
	if err := login(context.Background(), []string{"--key", "test-key"}); err != nil {
		t.Fatal(err)
	}
	if err := login(context.Background(), []string{"--key", "wrong"}); err == nil {
		t.Fatal("invalid key accepted")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c credentials
	if json.Unmarshal(data, &c) != nil || c.Key != "test-key" || c.APIURL != server.URL {
		t.Fatal("saved credentials did not survive failed login")
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("expected owner-only credential file")
	}
}

func TestDeviceLogin(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		success        bool
	}{
		{"approved", `{"access_token":"ormo_sk_example","workspace":"Test fleet"}`, true},
		{"denied", `{"error":"access_denied"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "POST" || r.PostFormValue("client_id") != "ormo-cli" {
					t.Error("bad device request")
				}
				switch r.URL.Path {
				case "/oauth/device":
					fmt.Fprint(w, `{"device_code":"private","user_code":"ABCDE-FG234","verification_uri":"https://example.org/cli","expires_in":30,"interval":1}`)
				case "/oauth/token":
					if r.PostFormValue("device_code") != "private" || r.PostFormValue("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
						t.Error("bad token request")
					}
					if !tc.success {
						w.WriteHeader(http.StatusBadRequest)
					}
					fmt.Fprint(w, tc.response)
				default:
					t.Error("unexpected endpoint")
				}
			}))
			defer server.Close()
			a := api{base: server.URL, http: server.Client()}
			token, workspace, err := a.deviceLogin(context.Background(), true)
			if tc.success && (err != nil || token != "ormo_sk_example" || workspace != "Test fleet") {
				t.Fatal("expected approved login")
			}
			if !tc.success && (err == nil || token != "") {
				t.Fatal("denied login succeeded")
			}
		})
	}
}
