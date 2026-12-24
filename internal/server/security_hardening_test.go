package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"sync"
	"testing"
)

func TestConcurrentConfigReloadAndProfileAutonomyHandlersRace(t *testing.T) {
	env := setupTestServer(t, nil)

	client := &http.Client{}
	const workers = 6
	const iters = 15

	var wg sync.WaitGroup
	errCh := make(chan error, workers*iters)

	doPost := func(path string, payload any) error {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		req, err := http.NewRequest(http.MethodPost, env.baseURL+path, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+env.authToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("POST %s returned %d", path, resp.StatusCode)
		}
		return nil
	}

	wg.Add(4)
	go func() {
		defer wg.Done()
		sets := []string{"agy-default", "agy-economy"}
		for i := 0; i < iters; i++ {
			if err := doPost("/api/system/profile-set", map[string]string{
				"profile_set": sets[i%len(sets)],
				"scope":       "local",
			}); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		modes := []string{"workspace-auto", "supervised"}
		for i := 0; i < iters; i++ {
			if err := doPost("/api/system/autonomy", map[string]string{
				"default_autonomy": modes[i%len(modes)],
				"scope":            "local",
			}); err != nil {
				errCh <- err
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			req, err := http.NewRequest(http.MethodGet, env.baseURL+"/api/system/status", nil)
			if err != nil {
				errCh <- err
				return
			}
			req.Header.Set("Authorization", "Bearer "+env.authToken)
			resp, err := client.Do(req)
			if err != nil {
				errCh <- err
				return
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errCh <- fmt.Errorf("GET /api/system/status returned %d", resp.StatusCode)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iters; i++ {
			if err := env.ws.Reload(); err != nil {
				errCh <- err
				return
			}
		}
	}()

	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent config/handler race error: %v", err)
	}
}

func TestLogoutCrossPortCSRFRejected(t *testing.T) {
	env := setupTestServer(t, nil)

	jar, _ := cookiejar.New(nil)
	client := &http.Client{
		Jar: jar,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Bootstrap valid cookie session.
	resp, err := client.Get(env.baseURL + "/auth/bootstrap?token=" + env.authToken)
	if err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("expected 303 on bootstrap, got %d", resp.StatusCode)
	}

	// Cross-port Sec-Fetch-Site: same-site must be rejected with 403.
	req1, _ := http.NewRequest(http.MethodPost, env.baseURL+"/auth/logout", nil)
	req1.Header.Set("Sec-Fetch-Site", "same-site")
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatalf("cross-port logout sfs: %v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-port Sec-Fetch-Site logout, got %d", resp1.StatusCode)
	}

	// Cross-port Origin must be rejected with 403.
	req2, _ := http.NewRequest(http.MethodPost, env.baseURL+"/auth/logout", nil)
	req2.Header.Set("Origin", "http://127.0.0.1:3000")
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatalf("cross-port logout origin: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-port Origin logout, got %d", resp2.StatusCode)
	}

	// Session must still be active after rejected CSRF attempts.
	statusReq, _ := http.NewRequest(http.MethodGet, env.baseURL+"/api/system/status", nil)
	statusReq.Header.Set("Sec-Fetch-Site", "same-origin")
	statusResp, err := client.Do(statusReq)
	if err != nil {
		t.Fatalf("status after rejected logout: %v", err)
	}
	statusResp.Body.Close()
	if statusResp.StatusCode != http.StatusOK {
		t.Fatalf("expected session to remain active (200), got %d", statusResp.StatusCode)
	}

	// Same-origin logout succeeds and invalidates session.
	req3, _ := http.NewRequest(http.MethodPost, env.baseURL+"/auth/logout", nil)
	req3.Header.Set("Sec-Fetch-Site", "same-origin")
	req3.Header.Set("Origin", env.baseURL)
	resp3, err := client.Do(req3)
	if err != nil {
		t.Fatalf("same-origin logout: %v", err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on same-origin logout, got %d", resp3.StatusCode)
	}
}

func TestBrowserSessionsBounded(t *testing.T) {
	env := setupTestServer(t, nil)

	noRedirect := &http.Client{
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	var firstCookie, lastCookie *http.Cookie
	for i := 0; i < 160; i++ {
		resp, err := noRedirect.Get(env.baseURL + "/auth/bootstrap?token=" + env.authToken)
		if err != nil {
			t.Fatalf("bootstrap %d: %v", i, err)
		}
		cookies := resp.Cookies()
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther || len(cookies) == 0 {
			t.Fatalf("bootstrap %d failed: status=%d cookies=%d", i, resp.StatusCode, len(cookies))
		}
		if i == 0 {
			firstCookie = cookies[0]
		}
		lastCookie = cookies[0]
	}

	// Oldest session should have been evicted once cap (128) was exceeded.
	reqOld, _ := http.NewRequest(http.MethodGet, env.baseURL+"/api/system/status", nil)
	reqOld.AddCookie(firstCookie)
	reqOld.Header.Set("Sec-Fetch-Site", "same-origin")
	respOld, err := noRedirect.Do(reqOld)
	if err != nil {
		t.Fatalf("old session request: %v", err)
	}
	respOld.Body.Close()
	if respOld.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected oldest session to be evicted (401), got %d", respOld.StatusCode)
	}

	// Newest session must remain valid.
	reqNew, _ := http.NewRequest(http.MethodGet, env.baseURL+"/api/system/status", nil)
	reqNew.AddCookie(lastCookie)
	reqNew.Header.Set("Sec-Fetch-Site", "same-origin")
	respNew, err := noRedirect.Do(reqNew)
	if err != nil {
		t.Fatalf("new session request: %v", err)
	}
	respNew.Body.Close()
	if respNew.StatusCode != http.StatusOK {
		t.Fatalf("expected newest session to remain valid (200), got %d", respNew.StatusCode)
	}
}
