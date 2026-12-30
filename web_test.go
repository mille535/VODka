package vodka_test

// Guards for the embedded interface (M4): the app is served at "/",
// provider text only ever reaches the DOM through textContent (no
// innerHTML and friends, spec section 10), there are no inline
// scripts (the CSP allows only the application's own files), and
// every module app.js imports is embedded.

import (
	"io/fs"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"vodka"
)

func TestInterfaceServedAtRoot(t *testing.T) {
	for _, name := range []string{"index.html", "app.js", "messages.js", "urlstate.js", "selection.js", "style.css"} {
		if _, err := fs.Stat(vodka.WebFS, name); err != nil {
			t.Errorf("embedded interface is missing %s: %v", name, err)
		}
	}
	// Test modules and package metadata must not be served.
	for _, name := range []string{"package.json", "urlstate.test.mjs"} {
		if _, err := fs.Stat(vodka.WebFS, name); err == nil {
			t.Errorf("%s must not be part of the served interface", name)
		}
	}
}

func TestNoHTMLInjectionSinks(t *testing.T) {
	forbidden := []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write"}
	err := fs.WalkDir(vodka.WebFS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".js") {
			return err
		}
		data, err := fs.ReadFile(vodka.WebFS, p)
		if err != nil {
			return err
		}
		for _, sink := range forbidden {
			if strings.Contains(string(data), sink) {
				t.Errorf("%s uses %s: provider text must reach the DOM through textContent (spec section 10)", p, sink)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestNoInlineScripts(t *testing.T) {
	data, err := fs.ReadFile(vodka.WebFS, "index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(data)
	// Every <script> tag must reference an own file; inline script
	// bodies and event handler attributes are refused by the CSP.
	for _, m := range regexp.MustCompile(`(?is)<script\b[^>]*>`).FindAllString(html, -1) {
		if !strings.Contains(m, "src=") {
			t.Errorf("inline script tag: %s", m)
		}
	}
	for _, attr := range []string{"onclick=", "onload=", "onerror="} {
		if strings.Contains(strings.ToLower(html), attr) {
			t.Errorf("index.html uses the %s attribute", attr)
		}
	}
}

func TestAppImportsAreEmbedded(t *testing.T) {
	data, err := fs.ReadFile(vodka.WebFS, "app.js")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`from\s+"\./([a-z]+\.js)"`)
	for _, m := range re.FindAllStringSubmatch(string(data), -1) {
		name := m[1]
		if _, err := fs.Stat(vodka.WebFS, name); err != nil {
			t.Errorf("app.js imports ./%s, which is not embedded", name)
		}
	}
	// Sanity: the import pattern is actually used.
	if !re.MatchString(string(data)) {
		t.Fatal("no module imports found in app.js; the test no longer checks anything")
	}
}

// TestWebUnitTests runs the node tests for the pure interface logic
// (selection, URL state, messages). They are skipped when node is not
// installed; the logic itself has no Go counterpart.
func TestWebUnitTests(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	// go test runs with the working directory at the package
	// directory, which is the repository root.
	cmd := exec.Command(node, "--test", "web/urlstate.test.mjs", "web/selection.test.mjs", "web/messages.test.mjs")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("node --test failed: %v\n%s", err, out)
	}
	t.Logf("node interface tests:\n%s", out)
}
