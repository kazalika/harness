package web

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedWebStaticAutonomousAndCSPCompliant(t *testing.T) {
	st, err := StaticFS()
	if err != nil {
		t.Fatalf("StaticFS: %v", err)
	}

	required := []string{"index.html", "styles.css", "app.js", "markdown.js"}
	for _, name := range required {
		if _, err := fs.Stat(st, name); err != nil {
			t.Fatal(err)
		}
	}
	err = fs.WalkDir(st, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := fs.ReadFile(st, name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if len(data) == 0 {
			t.Fatalf("%s is empty", name)
		}
		content := string(data)

		// Verify 100% offline autonomy: no external CDN or font URLs in HTML/CSS.
		if strings.HasSuffix(name, ".html") || strings.HasSuffix(name, ".css") {
			if strings.Contains(content, "http://") || strings.Contains(content, "https://") {
				t.Fatalf("%s must not reference external URLs for 100%% offline autonomy", name)
			}
		}

		// Verify CSP script-src 'self' compliance: no inline event attributes.
		for _, inlineHandler := range []string{"onclick=", "onload=", "onerror=", "onsubmit=", "onchange="} {
			// Minified vendor JS assigns throwOnError and ConnectionError.
			// Require an attribute boundary there, preserving stricter app checks.
			if strings.HasPrefix(name, "vendor/") && strings.HasSuffix(name, ".js") {
				if regexp.MustCompile(`(?i)\s` + inlineHandler).MatchString(content) {
					t.Fatalf("%s contains inline handler %q", name, inlineHandler)
				}
				continue
			}
			if strings.Contains(strings.ToLower(content), inlineHandler) {
				t.Fatalf("%s contains forbidden inline event handler %q (violates CSP script-src 'self')", name, inlineHandler)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
