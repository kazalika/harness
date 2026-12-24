package main

import "testing"

func TestOpenBrowserSafeRejectsUnsafeURLs(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"ms-msdt:/id PCWDiagnostic",
		"http://127.0.0.1:7470/\r\nStart-Process calc",
		"http://127.0.0.1:7470/\x00foo",
	}
	for _, u := range bad {
		if err := openBrowserSafe(u); err == nil {
			t.Errorf("expected openBrowserSafe(%q) to fail, got nil", u)
		}
	}
}
