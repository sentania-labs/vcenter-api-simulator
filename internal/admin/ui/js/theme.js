// Theme before first paint: ?theme=dark|light, else the saved choice, else the
// system's. A file of its own, loaded without "module" so that it runs before
// the page is drawn: the console's content policy allows no inline script.
(function () {
  var q = /[?&]theme=(dark|light)/.exec(location.search), t = q ? q[1] : null;
  try { if (!t) t = localStorage.getItem('vcs-theme'); } catch (e) {}
  if (!t && window.matchMedia && matchMedia('(prefers-color-scheme: dark)').matches) t = 'dark';
  document.documentElement.setAttribute('data-theme', t === 'dark' ? 'dark' : 'light');
})();
