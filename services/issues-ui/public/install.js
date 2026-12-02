// Copy-to-clipboard buttons for install.html. External file: the site CSP forbids inline scripts.
document.querySelectorAll("button[data-target]").forEach(function (btn) {
  var label = btn.textContent;
  var status = document.getElementById("copy-status");
  function flash(text, message) {
    btn.textContent = text;
    if (status) status.textContent = message;
    setTimeout(function () {
      btn.textContent = label;
      if (status) status.textContent = "";
    }, 1500);
  }
  btn.addEventListener("click", function () {
    var el = document.getElementById(btn.getAttribute("data-target"));
    if (!el) return;
    if (!navigator.clipboard) {
      flash("Select text", "Clipboard unavailable. Select the command and copy it manually.");
      return;
    }
    navigator.clipboard.writeText(el.textContent).then(
      function () { flash("Copied", "Copied to clipboard"); },
      function () { flash("Failed", "Copy failed. Select the command and copy it manually."); }
    );
  });
});
