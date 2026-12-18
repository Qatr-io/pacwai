/* pacwai site — theme + mobile nav + copy buttons. No dependencies. */
(function () {
  var root = document.documentElement;
  var saved = null;
  try { saved = localStorage.getItem("pacwai-theme"); } catch (e) {}
  if (saved === "light" || saved === "dark") root.setAttribute("data-theme", saved);

  document.addEventListener("DOMContentLoaded", function () {
    var toggle = document.querySelector(".theme-toggle");
    if (toggle) {
      toggle.addEventListener("click", function () {
        var next = root.getAttribute("data-theme") === "dark" ? "light" : "dark";
        root.setAttribute("data-theme", next);
        try { localStorage.setItem("pacwai-theme", next); } catch (e) {}
      });
    }

    var btn = document.querySelector(".menu-btn");
    var links = document.querySelector(".nav-links");
    if (btn && links) {
      btn.addEventListener("click", function () { links.classList.toggle("open"); });
      links.addEventListener("click", function (e) {
        if (e.target.tagName === "A") links.classList.remove("open");
      });
    }

    document.querySelectorAll(".copy-btn").forEach(function (b) {
      b.addEventListener("click", function () {
        var code = b.parentElement.textContent.replace(b.textContent, "").trim();
        navigator.clipboard.writeText(code).then(function () {
          var old = b.textContent;
          b.textContent = "copied";
          setTimeout(function () { b.textContent = old; }, 1200);
        });
      });
    });

    var year = document.getElementById("year");
    if (year) year.textContent = String(new Date().getFullYear());
  });
})();
