/*
 * app.js — gnothective GUI interaction layer: progresívne
 * vylepšenie server-rendered GUI (klávesy, panel, review, toasty).
 * Vendored /static asset (go:embed), bez externých URL a build stepu; každý
 * prístup guardovaný (chýbajúci element = no-op), žiadne secrets.
 */
(function () {
  "use strict";

  var KEY_TIMEOUT = 1000;
  var REL_REFRESH = 30000;
  var TOAST_DEFAULT = 2600; // default toast auto-dismiss (ms) — anti-spam

  // ---- small helpers ----------------------------------------------------
  function on(type, fn) { document.addEventListener(type, fn); }
  function isEditable(el) {
    if (!el) return false;
    return el.tagName === "INPUT" || el.tagName === "TEXTAREA" ||
      el.tagName === "SELECT" || el.isContentEditable === true;
  }
  function isDialogOpen() {
    var ds = document.querySelectorAll("dialog");
    for (var i = 0; i < ds.length; i++) if (ds[i].open) return true;
    return false;
  }
  function navigate(url) { window.location.href = url; }

  // ---- keyboard registry (v1.2 §4.10) ------------------------------------
  // JEDEN zdroj pravdy pre skratky aj kbdhelp; bez handlera sa NEregistruje (D5/K-6).
  var registry = [];
  function registerKey(def) {
    if (!def || !def.key || typeof def.handler !== "function") return;
    var key = String(def.key);
    registry.push({
      key: key,
      shift: def.shift === true,
      screens: def.screens || [],
      display: def.display || key,
      label: def.label || "",
      handler: def.handler,
      keepDefault: def.keepDefault === true
    });
  }
  window.__keyRegistry = registry;                 // kbdhelp + test seam (AK)

  function currentScreen() {
    return document.body && document.body.dataset
      ? (document.body.dataset.screen || "") : "";
  }
  function screenMatches(entry) {
    if (!entry.screens || !entry.screens.length) return true;
    var s = currentScreen();
    for (var i = 0; i < entry.screens.length; i++) if (entry.screens[i] === s) return true;
    return false;
  }
  function findKey(key, shift) {
    // Screen-specific prednosť, shift presne.
    var fallback = null;
    for (var i = 0; i < registry.length; i++) {
      var e = registry[i];
      if (e.key !== key) continue;
      if (e.shift === shift) {
        if (!e.screens || !e.screens.length) {
          if (!fallback) fallback = e;
          continue;
        }
        if (screenMatches(e)) return e;
        continue;
      }
      if (e.shift) continue;
      if (!fallback) fallback = e;
    }
    return fallback;
  }
  function findChord(second) {
    for (var i = 0; i < registry.length; i++) {
      if (registry[i].key === "g " + second) return registry[i];
    }
    return null;
  }

  // ---- keyboard action helpers ------------------------------------------
  function openCheatsheet() {
    var d = document.getElementById("cheatsheet");
    if (!d) return;
    renderKbdHelp();                               // riadky VŽDY z registra (D5)
    if (d.showModal) d.showModal(); else d.setAttribute("open", "");
  }
  function closeCheatsheet(b) {
    var d = b.closest("dialog") || document.getElementById("cheatsheet");
    if (!d) return;
    if (d.close) d.close(); else d.removeAttribute("open");
  }
  function toggleCheatsheet() {
    var d = document.getElementById("cheatsheet");
    if (!d) return;
    if (d.open) { if (d.close) d.close(); else d.removeAttribute("open"); return; }
    openCheatsheet();
  }
  function closeOverlays() {
    var ds = document.querySelectorAll("dialog");
    for (var i = 0; i < ds.length; i++) {
      if (!ds[i].open) continue;
      if (ds[i].close) ds[i].close(); else ds[i].removeAttribute("open");
    }
    var menus = document.querySelectorAll("details.row-menu[open]");
    for (var j = 0; j < menus.length; j++) menus[j].open = false;
    var ae = document.activeElement;
    if (ae && isEditable(ae) && ae.blur) ae.blur();
  }
  function focusSearch() {
    var box = document.querySelector("input[type='search'][data-testid='search-input']") ||
      document.querySelector("input[type='search']");
    if (!box || box.disabled) return;
    if (box.focus) box.focus();
    if (box.select) box.select();
  }
  function goPath(href) {
    if (window.location.pathname !== href) navigate(href);
  }
  function focusedRow() {
    var ae = document.activeElement;
    return (ae && ae.closest) ? ae.closest("[data-row]") : null;
  }
  function focusElt(el) {
    if (!el) return;
    el.setAttribute("tabindex", "-1");
    if (el.focus) el.focus();
    if (el.scrollIntoView) el.scrollIntoView({ block: "nearest" });
  }
  function moveFocus(dir) {
    var rows = Array.prototype.slice.call(document.querySelectorAll("[data-row]"));
    if (!rows.length) return;
    var cur = focusedRow(), idx = cur ? rows.indexOf(cur) : -1;
    if (idx < 0) {
      idx = dir > 0 ? 0 : rows.length - 1;
    } else {
      idx += dir;
      if (idx < 0) idx = 0;
      if (idx >= rows.length) idx = rows.length - 1;
    }
    focusElt(rows[idx]);
  }
  function activateFocused(action) {
    var row = focusedRow();
    if (!row) return;
    var el = row.querySelector("[data-row-action=\"" + action + "\"]");
    if (el && el.click) el.click();
  }
  function openFocusedMenu() {
    var row = focusedRow();
    if (!row) return;
    var menu = row.querySelector("details.row-menu");
    if (!menu) return;
    menu.open = true;
    var first = menu.querySelector("input, button, select, textarea");
    if (first && first.focus) first.focus();
  }
  function isInteractive(el) {
    if (!el || !el.tagName) return false;
    switch (el.tagName) {
      case "BUTTON": case "A": case "INPUT": case "TEXTAREA": case "SELECT": case "SUMMARY":
        return true;
    }
    return el.isContentEditable === true;
  }
  // Enter (krok 3, K-5): akcia len keď je activeElement riadok [data-row]; tlačidlá neblokuje.
  function openFocusedRow(e) {
    var ae = document.activeElement;
    if (!ae || !ae.hasAttribute || !ae.hasAttribute("data-row")) return;
    if (isInteractive(ae)) return;
    var link = ae.querySelector("a[href]");
    if (link && link.click) { e.preventDefault(); link.click(); return; }
    var menu = ae.querySelector("details.row-menu");
    if (menu) { e.preventDefault(); menu.open = true; }
  }
  // kbdhelp Keys: "g d" → <kbd>g</kbd> <kbd>d</kbd>; "j / k" → <kbd>j</kbd> / <kbd>k</kbd>
  function kbdCell(display) {
    var td = document.createElement("td");
    var groups = String(display).split("/");
    for (var g = 0; g < groups.length; g++) {
      if (g > 0) td.appendChild(document.createTextNode(" / "));
      var parts = groups[g].trim().split(/\s+/);
      for (var i = 0; i < parts.length; i++) {
        if (!parts[i]) continue;
        if (i > 0) td.appendChild(document.createTextNode(" "));
        var k = document.createElement("kbd");
        k.textContent = parts[i];
        td.appendChild(k);
      }
    }
    return td;
  }
  // kbdhelp: len akcie s handlerom (D5/K-6), data-screens = scope.
  function renderKbdHelp() {
    var d = document.getElementById("cheatsheet");
    var tbody = d ? d.querySelector("tbody") : null;
    if (!tbody) return;
    while (tbody.firstChild) tbody.removeChild(tbody.firstChild);
    var seen = {};
    for (var i = 0; i < registry.length; i++) {
      var e = registry[i];
      if (typeof e.handler !== "function") continue;
      if (!screenMatches(e)) continue;
      var id = e.display + "|" + e.label;
      if (seen[id]) continue;
      seen[id] = true;
      var tr = document.createElement("tr");
      tr.setAttribute("data-key", e.key);
      tr.setAttribute("data-label", e.label);
      tr.setAttribute("data-screens", (e.screens || []).join(","));
      tr.appendChild(kbdCell(e.display));
      var td = document.createElement("td");
      td.textContent = e.label;
      tr.appendChild(td);
      tbody.appendChild(tr);
    }
  }

  // ---- side-panel detailu problému --------------------------------------
  var panelReqRow = null;
  function detailPanelEl() { return document.getElementById("detail-panel"); }
  function problemsLayoutEl() { return document.querySelector(".problems-layout"); }
  function panelIsOpen(p) { return !!p && p.getAttribute("hidden") === null; }
  function markSelectedRow(id) {
    var rows = document.querySelectorAll("[data-row]");
    for (var i = 0; i < rows.length; i++) {
      if (id && rows[i].getAttribute("data-id") === id) rows[i].setAttribute("data-selected", "true");
      else rows[i].removeAttribute("data-selected");
    }
  }
  // syncDetailPanel: otvorený panel ⇒ grid + výber podľa data-id, zavretý ⇒ plná šírka.
  function syncDetailPanel() {
    var p = detailPanelEl(), layout = problemsLayoutEl();
    if (!p) return;
    if (layout) {
      if (panelIsOpen(p)) layout.classList.add("panel-open");
      else layout.classList.remove("panel-open");
    }
    var id = panelIsOpen(p) ? (p.getAttribute("data-id") || "") : "";
    if (id) { markSelectedRow(id); return; }
    if (!document.querySelector("[data-row][data-selected]")) {
      var first = document.querySelector("[data-row]");
      if (first) first.setAttribute("data-selected", "true");
    }
  }
  function selectedRow() {
    return document.querySelector("[data-row][data-selected]") || focusedRow();
  }
  // openDetailPanel — htmx request riadku (hx-get/hx-push-url zo servera).
  function openDetailPanel(row) {
    if (!row || !window.htmx || !row.hasAttribute("hx-get")) return;
    // Posledný výber vyhráva: starší request zrušený (htmx:abort), neskorý neprepíše panel.
    if (panelReqRow && panelReqRow !== row) window.htmx.trigger(panelReqRow, "htmx:abort");
    panelReqRow = row;
    markSelectedRow(row.getAttribute("data-id"));
    window.htmx.trigger(row, "openDetail");
  }
  function closeDetailPanel() {
    var p = detailPanelEl();
    if (!p || !panelIsOpen(p)) return;
    p.setAttribute("hidden", "");
    p.removeAttribute("data-id");
    while (p.firstChild) p.removeChild(p.firstChild);
    syncDetailPanel();
  }
  // rowStep — j/k na problems: posun výberu + načítanie panelu.
  function rowStep(dir) {
    var rows = Array.prototype.slice.call(document.querySelectorAll("[data-row]"));
    if (!rows.length) return;
    var cur = focusedRow() || document.querySelector("[data-row][data-selected]");
    var idx = cur ? rows.indexOf(cur) : -1;
    if (idx < 0) {
      idx = dir > 0 ? 0 : rows.length - 1;
    } else {
      idx += dir;
      if (idx < 0) idx = 0;
      if (idx >= rows.length) idx = rows.length - 1;
    }
    var row = rows[idx];
    focusElt(row);
    if (currentScreen() === "problems") openDetailPanel(row);
  }
  // Enter na problems (D5): panel vybraného riadku; guard #5 je v dispatchere.
  function openSelectedPanel(e) {
    if (isInteractive(document.activeElement)) return;
    var row = selectedRow();
    if (!row) return;
    if (e && e.preventDefault) e.preventDefault();
    openDetailPanel(row);
  }
  // Esc na problems: zavrie panel + plná šírka; overlaye rieši closeOverlays.
  function escapeProblems() {
    closeOverlays();
    closeDetailPanel();
  }

  // ---- review queue: klávesy rozhodovania -------------------------------
  // 1 rozhodnutie = j/k + ⇧+a/d/r/u, auto-advance, undo 5 s (server).
  var reviewReqRow = null;
  var reviewFocusId = "";
  var lastDecidedId = "";
  var twoStep = { id: "", armed: false };

  function reviewCard() { return document.getElementById("review-focus-card"); }
  function reviewCardId() {
    var c = reviewCard();
    return c ? (c.getAttribute("data-id") || "") : "";
  }
  function reviewRows() {
    return Array.prototype.slice.call(
      document.querySelectorAll("#review-queue-rows [data-id]"));
  }
  function markReviewRow(id) {
    var rows = reviewRows();
    for (var i = 0; i < rows.length; i++) {
      if (id && rows[i].getAttribute("data-id") === id) rows[i].setAttribute("data-selected", "");
      else rows[i].removeAttribute("data-selected");
    }
  }
  // markReviewRowDecided: rozhodnutý bod ostáva v DOM (fronta sa len appenduje), kurzor ho preskočí.
  function markReviewRowDecided(id, decided) {
    var rows = reviewRows();
    for (var i = 0; i < rows.length; i++) {
      if (rows[i].getAttribute("data-id") !== id) continue;
      if (decided) rows[i].setAttribute("data-decided", "1");
      else rows[i].removeAttribute("data-decided");
    }
  }
  // resetTwoStep: stav sa ruší pri zmene karty (druhé potvrdenie = videný bod).
  function resetTwoStep() {
    twoStep.id = "";
    twoStep.armed = false;
    var card = reviewCard();
    if (!card) return;
    var forms = card.querySelectorAll("form[data-review-two-step]");
    for (var i = 0; i < forms.length; i++) forms[i].removeAttribute("data-review-two-step-armed");
    var hints = card.querySelectorAll("[data-review-two-step-hint]");
    for (var j = 0; j < hints.length; j++) hints[j].setAttribute("hidden", "");
    // krok sa vracia na 1 — inak by ďalší prvý stisk poslal confirm_step=2.
    var steps = card.querySelectorAll("input[data-review-confirm-step]");
    for (var n = 0; n < steps.length; n++) {
      steps[n].value = "1";
      steps[n].setAttribute("value", "1");
    }
    var expanded = card.querySelectorAll("[data-review-expanded]");
    for (var k = 0; k < expanded.length; k++) expanded[k].removeAttribute("data-review-expanded");
  }
  // armTwoStep: 1. ⇧+a = 0 requestov, rozklikne dôkazy + hint 2/2 (P1).
  function armTwoStep(id) {
    var card = reviewCard();
    var form = card ? card.querySelector("form[data-review-two-step]") : null;
    if (!form) return false;
    twoStep.id = id;
    twoStep.armed = true;
    form.setAttribute("data-review-two-step-armed", "1");
    var hint = form.querySelector("[data-review-two-step-hint]");
    if (hint) hint.removeAttribute("hidden");
    var targets = card.querySelectorAll("[data-review-two-step-target]");
    for (var i = 0; i < targets.length; i++) {
      targets[i].removeAttribute("hidden");
      targets[i].setAttribute("data-review-expanded", "1");
      if (targets[i].scrollIntoView) targets[i].scrollIntoView({ block: "nearest" });
    }
    return true;
  }
  // decideCurrent: rozhodnutie cez existujúci formulár karty (UI-10).
  function decideCurrent(action) {
    var card = reviewCard();
    var id = card ? (card.getAttribute("data-id") || "") : "";
    if (!id) return;
    var form = card.querySelector("form[data-testid='review-action-" + action + "']");
    if (!form) {
      toastInfo("This item kind does not offer the action \"" + action + "\".");
      return;
    }
    if (action === "confirm" && form.hasAttribute("data-review-two-step")) {
      if (!(twoStep.armed && twoStep.id === id)) {
        if (!armTwoStep(id)) return;
        toastInfo("Step 1/2 — a finding is confirmed twice: surviving hypotheses and evidence are in the card. Press ⇧+a again (2/2).");
        return;
      }
      var step = form.querySelector("input[data-review-confirm-step]");
      if (step) { step.value = "2"; step.setAttribute("value", "2"); }
    }
    // Posledný stisk vyhráva: ?item= request zrušený (htmx:abort), neprepíše kartu.
    if (reviewReqRow && window.htmx) {
      window.htmx.trigger(reviewReqRow, "htmx:abort");
      reviewReqRow = null;
    }
 // htmx inicializuje swpnutý obsah asynchrónne → guard htmx.process(card). PIT-2026-1117-001.
    if (window.htmx && typeof window.htmx.process === "function") window.htmx.process(card);
    var btn = form.querySelector("button[type='submit']") || form.querySelector("button");
    if (btn && btn.click) btn.click();
  }
  // reviewTypoGuard: samo a/d/r/u = 0 requestov, len upozornenie (AC).
  function reviewTypoGuard(key) {
    toastInfo("Decision requires ⇧+" + key + " (typo protection).");
  }
  // rowStepReview: ďalší PENDING podľa data-id (poradie drží server, D4).
  function rowStepReview(dir) {
    var all = reviewRows(), rows = [], i;
    for (i = 0; i < all.length; i++) {
      if (all[i].getAttribute("data-decided") !== "1") rows.push(all[i]);
    }
    if (!rows.length) return;
    var curId = reviewCardId(), idx = -1;
    for (i = 0; i < rows.length; i++) {
      if (rows[i].getAttribute("data-id") === curId) { idx = i; break; }
    }
    if (idx < 0) {
      idx = dir > 0 ? 0 : rows.length - 1;
    } else {
      idx += dir;
      if (idx < 0) idx = 0;
      if (idx >= rows.length) idx = rows.length - 1;
    }
    var row = rows[idx], id = row.getAttribute("data-id");
    if (!id || !window.htmx || !row.hasAttribute("hx-get")) return;
    resetTwoStep();
    if (reviewReqRow && reviewReqRow !== row) window.htmx.trigger(reviewReqRow, "htmx:abort");
    reviewReqRow = row;
    markReviewRow(id);
    focusElt(row);
    window.htmx.trigger(row, "openReviewCard");
  }
  function stepReview(dir) {
    if (currentScreen() === "reviewqueue") rowStepReview(dir);
    else rowStep(dir);
  }
  // undoLastDecision (z ≤5 s): okno aj actor vynucuje server (409 ⇒ error toast).
  function undoLastDecision() {
    if (!lastDecidedId) {
      toastInfo("Nothing to undo — there is no decision in this window.");
      return;
    }
    if (!window.htmx || !reviewCard()) return;
    reviewPost("/review-queue/" + encodeURIComponent(lastDecidedId) + "/undo", "outerHTML");
  }
  function claimCurrent() {
    var id = reviewCardId();
    if (!id || !window.htmx) return;
    reviewPost("/review-queue/" + encodeURIComponent(id) + "/claim", "none");
  }
  function reviewPost(url, swap) {
    window.htmx.ajax("POST", url, { target: "#review-focus-card", swap: swap });
  }
  // reviewActionPath — "/review-queue/{id}/{decide|undo|claim}" → {id, action}.
  function reviewActionPath(detail) {
    var path = "";
    if (detail && detail.pathInfo && detail.pathInfo.requestPath) {
      path = detail.pathInfo.requestPath;
    } else if (detail && detail.xhr && detail.xhr.responseURL) {
      try { path = new URL(detail.xhr.responseURL).pathname; } catch (e) { path = ""; }
    }
    var m = /^\/review-queue\/([^\/?#]+)\/(decide|undo|claim)$/.exec(path || "");
    if (!m) return null;
    return { id: decodeURIComponent(m[1]), action: m[2] };
  }
  function onReviewActionDone(detail) {
    var a = reviewActionPath(detail);
    if (!a) return;
    if (a.action === "decide") {
      lastDecidedId = a.id;
      markReviewRowDecided(a.id, true);
      toastInfo("Decided · " + a.id);
    } else if (a.action === "undo") {
      lastDecidedId = "";
      markReviewRowDecided(a.id, false);
      toastInfo("Returned to queue · " + a.id);
    } else {
      toastInfo("Claimed · " + a.id);
    }
  }
  // reviewErrorText — dôvod z chybového fragmentu pri reálnom HTTP statuse;
  function reviewErrorText(detail) {
    var txt = "";
    if (detail && detail.xhr) { try { txt = detail.xhr.responseText || ""; } catch (e) { txt = ""; } }
    if (txt) {
      try {
        var doc = new DOMParser().parseFromString(txt, "text/html");
        var box = doc.querySelector("[data-testid='review-action-error']") ||
          doc.querySelector(".error-banner") || doc.querySelector("[role='alert']") ||
          doc.querySelector(".toast-error .toast-message") || doc.querySelector(".toast-message");
        if (box) {
          var s = (box.textContent || "").replace(/^Action failed\s*—\s*/, "").trim();
          if (s) return s;
        }
      } catch (e) { /* fallback nižšie */ }
    }
    var st = detail && detail.xhr ? detail.xhr.status : 0;
    return st ? "Action failed (HTTP " + st + ")" : "Action failed.";
  }
  // Úspech = fragment karty; odmietnutie = 200 + toast, neswapovať.
  var REVIEW_CARD_MARKER = "id=\"review-focus-card\"";
  function isReviewFragment(detail) {
    return !!detail && !!detail.xhr && typeof detail.xhr.responseText === "string" &&
      detail.xhr.responseText.indexOf(REVIEW_CARD_MARKER) >= 0;
  }
  function onHtmxBeforeSwap(e) {
    var detail = e ? e.detail : null;
    if (!detail || !detail.xhr || !reviewActionPath(detail)) return;
    var st = detail.xhr.status;
    if (st < 200 || st >= 300) return;
    if (isReviewFragment(detail)) return;
    detail.shouldSwap = false;
    toastError(reviewErrorText(detail));
  }
  function onHtmxAfterRequest(e) {
    var detail = e ? e.detail : null;
    if (!detail || !detail.xhr) return;
    var st = detail.xhr.status;
    if (st < 200 || st >= 400) return;
    if (!isReviewFragment(detail)) return;
    onReviewActionDone(detail);
  }
  function onHtmxResponseError(e) {
    var detail = e ? e.detail : null;
    if (!reviewActionPath(detail)) return;
    toastError(reviewErrorText(detail));
  }
  // syncReviewFocus: fronta sa len appenduje, kartu mení výhradne rozhodnutie/navigácia, kurzor z data-id.
  function syncReviewFocus() {
    var id = reviewCardId();
    if (id === reviewFocusId) return;
    reviewFocusId = id;
    reviewReqRow = null;
    resetTwoStep();
    markReviewRow(id);
  }

  // ---- citation popover -------------------------------------------------
  // Excerpt TEJ istej investigácie; Esc/klik mimo zavrie (a11y).
  var citChip = null;
  function closeInvEvidence() {
    var slot = document.getElementById("inv-evidence-slot");
    if (!slot || !slot.firstChild) return;
    while (slot.firstChild) slot.removeChild(slot.firstChild);
    if (citChip && document.contains(citChip)) citChip.focus();
    citChip = null;
  }
  on("click", function (e) {
    var t = e.target;
    if (!t || !t.closest) return;
    var chip = t.closest("[data-testid='cit-chip'],[data-testid='receipt-row']");
    if (chip) { citChip = chip; return; }
    if (!t.closest("#inv-evidence-slot")) closeInvEvidence();
  });

  // ---- registered shortcuts ---------------------------------------------
  registerKey({ key: "1", label: "Overview (/)", handler: function () { goPath("/"); } });
  registerKey({ key: "2", label: "Problems (/problems)", handler: function () { goPath("/problems"); } });
  registerKey({ key: "3", label: "Review (/review-queue)", handler: function () { goPath("/review-queue"); } });
  registerKey({ key: "4", label: "Admin (/config)", handler: function () { goPath("/config"); } });
  registerKey({ key: "/", label: "Focus search", handler: focusSearch });
  registerKey({ key: "Escape", label: "Close dialog / row menu, leave input", handler: closeOverlays, keepDefault: true });
  registerKey({ key: "?", label: "Keyboard shortcuts (this dialog)", handler: toggleCheatsheet });
  // migrované pôvodné skratky (bez zmeny správania)
  registerKey({ key: "g d", label: "Dashboard (/)", handler: function () { goPath("/"); } });
  registerKey({ key: "g p", label: "Problems (/problems)", handler: function () { goPath("/problems"); } });
  registerKey({ key: "j", display: "j / k", screens: ["problems", "reviewqueue"], label: "Row down / up (review: next / previous item)", handler: function () { stepReview(1); } });
  registerKey({ key: "k", display: "j / k", screens: ["problems", "reviewqueue"], label: "Row down / up (review: next / previous item)", handler: function () { stepReview(-1); } });
  registerKey({ key: "i", screens: ["problems"], label: "Investigate focused row", handler: function () { activateFocused("investigate"); } });
  registerKey({ key: "a", screens: ["problems"], label: "Ack focused row", handler: function () { openFocusedMenu(); } });
  // side-panel skratky idú do registra → kbdhelp ich vygeneruje sám (D5).
  registerKey({ key: "Enter", screens: ["problems"], label: "Open detail panel (selected row)", handler: openSelectedPanel });
  registerKey({ key: "Escape", screens: ["problems"], display: "Esc", label: "Close detail panel (Problems)", handler: escapeProblems, keepDefault: true });
  registerKey({ key: "Escape", screens: ["investigation"], display: "Esc", label: "Close evidence excerpt", handler: function () { closeOverlays(); closeInvEvidence(); }, keepDefault: true });
  registerKey({ key: "s", screens: ["investigation"], label: "Stop running investigation", handler: function () {
    var b = document.getElementById("inv-stop"); if (b && !b.disabled && b.click) b.click();
  } });
  // review queue (D5): rozhodnutie len so Shiftom; samo a/d/r/u = 0 requestov; scope = data-screen.
  var REVIEW_SCOPE = ["reviewqueue"];
  var REVIEW_TYPO_DISPLAY = "a / d / r / u";
  var REVIEW_TYPO_LABEL = "only with ⇧ — nothing is sent without Shift (typo protection)";
  registerKey({ key: "a", shift: true, screens: REVIEW_SCOPE, display: "⇧+a", label: "Confirm PROVEN (valuable finding: 1st press expands, 2nd decides)", handler: function () { decideCurrent("confirm"); } });
  registerKey({ key: "d", shift: true, screens: REVIEW_SCOPE, display: "⇧+d", label: "Downgrade to UNRESOLVED", handler: function () { decideCurrent("downgrade"); } });
  registerKey({ key: "r", shift: true, screens: REVIEW_SCOPE, display: "⇧+r", label: "Send back to re-investigation", handler: function () { decideCurrent("reinvestigate"); } });
  registerKey({ key: "u", shift: true, screens: REVIEW_SCOPE, display: "⇧+u", label: "Close as finding", handler: function () { decideCurrent("close"); } });
  registerKey({ key: "a", screens: REVIEW_SCOPE, display: REVIEW_TYPO_DISPLAY, label: REVIEW_TYPO_LABEL, handler: function () { reviewTypoGuard("a"); } });
  registerKey({ key: "d", screens: REVIEW_SCOPE, display: REVIEW_TYPO_DISPLAY, label: REVIEW_TYPO_LABEL, handler: function () { reviewTypoGuard("d"); } });
  registerKey({ key: "r", screens: REVIEW_SCOPE, display: REVIEW_TYPO_DISPLAY, label: REVIEW_TYPO_LABEL, handler: function () { reviewTypoGuard("r"); } });
  registerKey({ key: "u", screens: REVIEW_SCOPE, display: REVIEW_TYPO_DISPLAY, label: REVIEW_TYPO_LABEL, handler: function () { reviewTypoGuard("u"); } });
  registerKey({ key: "z", screens: REVIEW_SCOPE, label: "Undo — undo the last decision (within 5 s)", handler: undoLastDecision });
  registerKey({ key: "p", screens: REVIEW_SCOPE, label: "Claim item (editor+)", handler: claimCurrent });

  // ---- single keydown dispatcher ----------------------------------------
  var chordPending = false;
  function resetChord() { chordPending = false; }
  on("keydown", function (e) {
    // P-3: žiadne Ctrl/Meta/Alt (kolízia s browser skratkami).
    if (e.ctrlKey || e.metaKey || e.altKey) { resetChord(); return; }
    // Enter: konzervatívna cesta (K-5) — nikdy neblokuje tlačidlá.
    if (e.key === "Enter") {
      var enter = findKey("Enter", e.shiftKey);
      if (enter && screenMatches(enter) && !isInteractive(document.activeElement)) {
        if (!enter.keepDefault) e.preventDefault();
        enter.handler(e);
        return;
      }
      openFocusedRow(e);
      return;
    }
    // krok 5: v inpute/textarea/select sa skratky ignorujú, okrem Esc (blur).
    if (isEditable(e.target) && e.key !== "Escape") return;
    // otvorený dialóg ⇒ len Esc a ? (toggle); ostatné skratky čakajú
    if (isDialogOpen() && e.key !== "Escape" && e.key !== "?") return;
    if (chordPending) {
      resetChord();
      var chord = findChord(e.key);
      if (chord && screenMatches(chord)) {
        if (!chord.keepDefault) e.preventDefault();
        chord.handler(e);
        return;
      }
    }
    if (e.key === "g") {
      chordPending = true;
      setTimeout(resetChord, KEY_TIMEOUT);
      return;
    }
    // Shift+letter = veľké písmeno (D), register drží malé (⇧+d).
    var key = e.key;
    if (e.shiftKey && key.length === 1) key = key.toLowerCase();
    var entry = findKey(key, e.shiftKey);
    if (!entry || !screenMatches(entry)) return;
    if (!entry.keepDefault) e.preventDefault();
    entry.handler(e);
  });

  // ---- copy-to-clipboard ------------------------------------------------
  function toastPush(msg, variant) {
    var isErr = variant === "error";
    var stack = document.getElementById("toast-stack") || document.body;
    var t = document.createElement("div");
    t.className = isErr ? "toast toast-error" : "toast toast-info";
    t.setAttribute("role", "status");
    // error = sticky; info = auto-dismiss.
    t.setAttribute("data-toast-type", isErr ? "error" : "info");
    if (!isErr) t.setAttribute("data-toast-duration", String(TOAST_DEFAULT));
    var m = document.createElement("span");
    m.className = "toast-message";
    m.textContent = msg;
    t.appendChild(m);
    var btn = document.createElement("button");
    btn.className = "toast-dismiss";
    btn.setAttribute("aria-label", "Dismiss");
    btn.textContent = "\u00d7";
    t.appendChild(btn);
    stack.appendChild(t);
    collapseToasts();
    scheduleToast(t);
  }
  function toastInfo(msg) { toastPush(msg, "info"); }
  function toastError(msg) { toastPush(msg, "error"); }
  function copyText(value, el) {
    function done() {
      toastInfo("Copied to clipboard");
      if (!el) return;
      var orig = el.getAttribute("title");
      el.setAttribute("title", "copied");
      setTimeout(function () {
        if (el.getAttribute("title") !== "copied") return;
        if (orig === null) el.removeAttribute("title"); else el.setAttribute("title", orig);
      }, 1500);
    }
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(value).then(done, function () { execCopy(value, done); });
    } else {
      execCopy(value, done);
    }
  }
  function execCopy(value, done) {
    var ta = document.createElement("textarea");
    ta.value = value;
    ta.style.position = "fixed"; ta.style.top = "-1000px"; ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.focus(); ta.select();
    try { if (document.execCommand("copy")) done(); } catch (e) { /* fallback failed */ }
    document.body.removeChild(ta);
  }

  // ---- toast lifecycle --------------------------------------------------
  function removeToast(t) { if (t && t.parentNode) t.parentNode.removeChild(t); }
  // anti-spam: max 1 auto-dismiss toast; sticky error sa NEZHADZUJE.
  function collapseToasts() {
    var stack = document.getElementById("toast-stack");
    if (!stack) return;
    var all = stack.querySelectorAll(".toast");
    var last = null;
    for (var i = 0; i < all.length; i++) {
      if (all[i].getAttribute("data-toast-type") === "error") continue;
      last = all[i];
    }
    for (var j = 0; j < all.length; j++) {
      if (all[j] === last) continue;
      if (all[j].getAttribute("data-toast-type") === "error") continue;
      removeToast(all[j]);
    }
  }
  function scheduleToast(t) {
    var type = t.getAttribute("data-toast-type");
    if (type === "error") return;
    var dur = parseInt(t.getAttribute("data-toast-duration"), 10);
    if (isNaN(dur)) dur = TOAST_DEFAULT;
    setTimeout(function () { removeToast(t); }, dur);
  }
  function scanToasts(root) {
    collapseToasts();
    var ts = root.querySelectorAll(".toast[data-toast-duration]");
    for (var i = 0; i < ts.length; i++) scheduleToast(ts[i]);
  }
  // onSwap: po každom swape kurzor fronty z data-id focus karty.
  function onSwap() {
    panelReqRow = null;
    scanToasts(document);
    upgradeAllTimes();
    syncDetailPanel();
    syncReviewFocus();
  }

  // ---- relative time ----------------------------------------------------
  function upgradeTime(el) {
    var dt = el.getAttribute("datetime");
    if (!dt) return;
    var t = new Date(dt);
    if (isNaN(t.getTime())) return;
    if (!el.hasAttribute("title")) el.setAttribute("title", (el.textContent || "").trim() || dt);
    var s = Math.floor((Date.now() - t.getTime()) / 1000);
    if (s < 0) return;
    var out;
    if (s < 60) out = "just now";
    else if (s < 3600) out = Math.floor(s / 60) + "m ago";
    else if (s < 86400) out = Math.floor(s / 3600) + "h ago";
    else out = Math.floor(s / 86400) + "d ago";
    if (!el.hasAttribute("data-absolute")) el.setAttribute("data-absolute", (el.textContent || "").trim());
    el.textContent = out;
  }
  function upgradeAllTimes() {
    var ts = document.querySelectorAll("time[datetime]");
    for (var i = 0; i < ts.length; i++) upgradeTime(ts[i]);
  }

  // ---- CSP-safe row activation -------------------------------------------
  // htmx 2.0.11 kompiluje click s event filtrom cez Function()/eval; CSP bez
  // 'unsafe-eval' ho zhodí a trigger ostane bez strážcu — guard drží JS nižšie.
  var PROBLEM_ROW_GUARD = ["a", "button", "summary", "input", "select", "textarea"].join(",");
  var REVIEW_ROW_GUARD = ["a", "button"].join(",");
  function rowActivationHit(t) {
    if (!t || !t.closest) return null;
    var problem = t.closest("[data-row]");
    if (problem) return { row: problem, event: "openDetail", guard: PROBLEM_ROW_GUARD };
    var review = t.closest("#review-queue-rows [data-id]");
    if (review) return { row: review, event: "openReviewCard", guard: REVIEW_ROW_GUARD };
    return null;
  }
  function activateRowFromClick(e) {
    var hit = rowActivationHit(e.target);
    if (!hit || !window.htmx) return;
    if (e.target.closest(hit.guard)) return;
    window.htmx.trigger(hit.row, hit.event);
  }

  // ---- one delegated click handler (copy / cheatsheet / toast-dismiss) --
  on("click", function (e) {
    var t = e.target;
    if (!t || !t.closest) return;
    if (t.closest("[data-close-detail-panel]")) { closeDetailPanel(); return; }
    if (t.closest("[data-cheatsheet-close]")) { closeCheatsheet(t); return; }
    if (t.closest("[data-open-cheatsheet]")) { e.preventDefault(); openCheatsheet(); return; }
    var copyEl = t.closest("[data-copy]");
    if (copyEl && !t.closest("a")) {
      e.preventDefault();
      var v = copyEl.getAttribute("data-copy");
      copyText(v == null ? (copyEl.textContent || "").trim() : v, copyEl);
      return;
    }
    var dismiss = t.closest(".toast-dismiss");
    if (dismiss) { removeToast(dismiss.closest(".toast")); return; }
    activateRowFromClick(e);
  });

  // ---- init -------------------------------------------------------------
  function init() {
    upgradeAllTimes();
    scanToasts(document);
    syncDetailPanel();
    reviewFocusId = reviewCardId();
    markReviewRow(reviewFocusId);
    setInterval(upgradeAllTimes, REL_REFRESH);
  }
  if (document.body) {
    document.body.addEventListener("htmx:afterSwap", onSwap);
    document.body.addEventListener("htmx:oobAfterSwap", onSwap);
    // review akcie: úspech ⇒ toast, zlyhanie ⇒ sticky error.
    document.body.addEventListener("htmx:beforeSwap", onHtmxBeforeSwap);
    document.body.addEventListener("htmx:afterRequest", onHtmxAfterRequest);
    document.body.addEventListener("htmx:responseError", onHtmxResponseError);
  }
  if (document.readyState === "loading") document.addEventListener("DOMContentLoaded", init);
  else init();
})();
// Generated/modified by AI csa-implementor, used model gti-litellm/deepseek-v4.1-flash
