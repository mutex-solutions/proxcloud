// Pre-paint theme init: proxcloud.theme = "light" | "dark" | absent(system).
// Loaded by a plain render-blocking <script src> in index.html, so it runs before the
// app bundle and there is no flash. A file, not an inline script: the console's
// Content-Security-Policy is script-src 'self' with no 'unsafe-inline'.
(function () {
  try {
    var t = localStorage.getItem("proxcloud.theme");
    var dark =
      t === "dark" ||
      (t !== "light" && window.matchMedia("(prefers-color-scheme: dark)").matches);
    document.documentElement.classList.toggle("dark", dark);
    var meta = document.querySelector('meta[name="theme-color"]:not([media])');
    if (meta) meta.setAttribute("content", dark ? "#0D0D0C" : "#F1F0EA");
  } catch {
    // storage blocked: the stylesheet default stands
  }
})();
