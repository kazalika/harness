# Offline Markdown assets

Created outside the worktree with npm packages katex@0.19.1, mermaid@11.17.2
and esbuild@0.28.2. The UI requires no npm installation or build step.

* KaTeX — copy LICENSE, dist/katex.min.js and dist/fonts/*.woff2. Keep only
  the first (WOFF2) source in each dist/katex.min.css font-face rule.
* Mermaid — copy LICENSE and bundle the upstream browser entry with
  `esbuild node_modules/mermaid/dist/mermaid.esm.min.mjs --format=esm --bundle --minify --legal-comments=external --outfile=mermaid.esm.min.js`.
  Keep the generated LEGAL.txt alongside the JS. The bundle includes third-party
  notices. URL strings in license comments and namespace identifiers are not
  network dependencies.

Run `uv run --with playwright python tests/markdown.py` and the release checks
after updates. The browser test intercepts requests locally and rejects external
requests, inline script execution and broken renderer imports.
