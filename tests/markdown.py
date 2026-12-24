"""uv run --with playwright python tests/markdown.py — offline Chromium regression checks."""
import os
import subprocess
import sys
import tempfile
from pathlib import Path
from urllib.parse import urlparse

from playwright.sync_api import sync_playwright

STATIC = Path(__file__).resolve().parents[1] / "web/static"
ORIGIN = "http://localhost"
CSP = ("default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; "
       "img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'none'")


def serve(route):
    url = urlparse(route.request.url)
    if url.netloc != "localhost":
        route.abort()
    elif url.path == "/":
        route.fulfill(content_type="text/html", headers={"Content-Security-Policy": CSP},
                      body="""<!doctype html><html data-theme="light"><meta charset="utf-8">
                      <link rel="stylesheet" href="/styles.css">
                      <link rel="stylesheet" href="/vendor/katex/katex.min.css">
                      <main id="main-stage"></main><aside id="peek"></aside></html>""")
    else:
        route.fulfill(path=STATIC / url.path.lstrip("/"))


with sync_playwright() as driver:
    browser = driver.chromium.launch()
    page = browser.new_page()
    errors, requests = [], []
    page.on("pageerror", lambda err: errors.append(str(err)))
    page.on("console", lambda msg: errors.append(msg.text) if msg.type == "error" else None)
    page.on("request", lambda req: requests.append(req.url))
    page.on("requestfailed", lambda req: errors.append(req.url))
    page.route("**/*", serve)
    page.goto(ORIGIN)
    page.evaluate("""async () => {
      const {renderMarkdown} = await import('/markdown.js');
      const {initMarkdownEnhancer, sanitizeSVG} = await import('/views/md-enhance.js');
      initMarkdownEnhancer();
      window.show = (s, root = 'main') => document.querySelector(root).innerHTML = renderMarkdown(s);
      window.clean = s => sanitizeSVG(s).outerHTML;
    }""")
    page.evaluate("s=>show(s)", r"""$100 $5.50 $HARNESS_HOME $PATH /tmp/$a$ \\$x$ `$y$`
<img src=x onerror=alert(1)> [bad](javascript:alert)
```mermaid
A-->B""")
    page.wait_for_timeout(100)
    assert not page.locator(".md-math-inline, img, a, .md-mermaid-stage").count()
    assert not any("/mermaid/" in url for url in requests)
    result = page.evaluate("s=>clean(s)", """<svg xmlns="http://www.w3.org/2000/svg">
      <script/><foreignObject/><use/><style>@import 'bad'</style><g onclick="bad">
      <rect fill="url(bad)" stroke="url(#bad)" href="bad" style="bad"/>
      <path marker-end="url(#local)" d="M0 0"/><text>ok</text></g></svg>""")
    assert "bad" not in result and "url(#md-ref-" in result and ">ok<" in result
    assert all(tag not in result for tag in ("<use", "<script", "<style", "<foreignObject"))
    page.evaluate("s=>show(s,'aside')", r"""$x^2$
$$
\frac{1}{2}
$$
```latex
\href{javascript:alert(1)}{unsafe}
```""")
    page.wait_for_selector("aside .katex", state="attached")
    assert page.locator("aside .katex").count() == 3 and not page.locator("aside a").count()
    page.evaluate("s=>show(s)", "```math\n" + "я" * 4097 + "\n```")
    assert not page.locator("main [data-tex]").count()
    page.evaluate("s=>show(s)", "```go\n" + "line\n" * 31 + "```")
    page.locator(".md-folded button[data-action=md-fold]").click()
    assert not page.locator(".md-folded").count()
    page.evaluate("s=>show(s)", "```mermaid\ngraph LR\nA-->B\n```")
    page.wait_for_selector(".md-mermaid-stage svg")
    chart = page.locator(".md-mermaid-stage svg").first
    assert not chart.locator("foreignObject, use, script, style, [href]").count()
    old = chart.get_attribute("id")
    page.evaluate("""async () => {
      const {fragment, patch} = await import('/views/patch.js');
      const {renderMarkdown} = await import('/markdown.js');
      patch(document.querySelector('main'), fragment('<main id="main-stage">' +
        renderMarkdown('```mermaid\\ngraph LR\\nA-->B\\n```') + '</main>'));
    }""")
    assert chart.get_attribute("id") == old
    page.evaluate("document.documentElement.dataset.theme='dark'")
    page.wait_for_function("id=>document.querySelector('.md-mermaid-stage svg').id!==id", arg=old)
    page.locator("[data-action=md-view]").click()
    assert page.locator("pre").first.is_visible()
    for source in ["bad syntax", "graph LR\n" + "A-->B\n"*121, "%%{init: {}}%%\ngraph TD"]:
        page.evaluate("s=>show(s)", "```mermaid\n" + source + "\n```")
        page.wait_for_selector(".md-mermaid-stage:not([hidden])")
        assert page.locator("main pre").is_visible() and not page.locator("main svg").count()
    assert not errors, errors
    assert all(url.startswith(ORIGIN + "/") for url in requests)
    browser.close()


# Exercise the real chat EventSource and the embedded UI from this checkout.
root = STATIC.parents[1]
with tempfile.TemporaryDirectory() as tmp:
    binary = Path(tmp) / "harness"
    subprocess.run(["go", "build", "-o", binary, "./cmd/harness"], cwd=root,
                   env={**os.environ, "CGO_ENABLED": "0"}, check=True)
    subprocess.run([sys.executable, root / "scripts/ui-bench/markdown_sse.py", binary],
                   cwd=root, check=True)
