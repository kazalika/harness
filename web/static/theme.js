// Blocking script before stylesheets. Apply stored preferences before paint.
(() => {
  const html = document.documentElement;
  let prefs = {};
  try {
    html.dataset.theme =
      (localStorage.getItem('harness.theme') || localStorage.getItem('harness_theme')) === 'dark'
        ? 'dark'
        : 'light';
    prefs = JSON.parse(localStorage.getItem('harness.typo')) || {};
  } catch {}
  html.dataset.font = ['blueprint', 'spec'].includes(prefs.font) ? prefs.font : 'terminal';
  html.dataset.density = ['compact', 'spacious'].includes(prefs.density) ? prefs.density : 'balanced';
  html.style.setProperty('--base', ([13, 15, 16].includes(prefs.size) ? prefs.size : 14) + 'px');
})();
