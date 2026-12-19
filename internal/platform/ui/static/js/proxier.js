// Proxier's keymap, search pop-up, keys sheet, dialogs and small widgets.
// Plain JS, no inline handlers (CSP). Every key maps to an element that is
// already on the page: data-goto, data-row, data-key, data-action.
(function () {
  'use strict';
  document.documentElement.classList.add('js');

  var $ = function (sel, root) { return (root || document).querySelector(sel); };
  var $$ = function (sel, root) { return Array.prototype.slice.call((root || document).querySelectorAll(sel)); };
  var escKey = function (k) { return window.CSS && CSS.escape ? CSS.escape(k) : k; };
  var submitForm = function (f) { if (f.requestSubmit) f.requestSubmit(); else f.submit(); };

  // ---- key line messages -------------------------------------------------
  var msgTimer;
  function say(text) {
    var m = $('#keymsg'), h = $('#keyhints');
    if (!m) return;
    m.textContent = text;
    m.classList.remove('hidden');
    if (h) h.classList.add('hidden');
    clearTimeout(msgTimer);
    msgTimer = setTimeout(function () {
      m.classList.add('hidden');
      if (h) h.classList.remove('hidden');
    }, 3200);
  }

  function typing(el) {
    if (!el) return false;
    var t = el.tagName;
    return t === 'INPUT' || t === 'TEXTAREA' || t === 'SELECT' || el.isContentEditable;
  }

  // ⌃N ⌃P move a selection down and up; physical key counts for non-Latin layouts.
  function ctrlStep(e) {
    if (!e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return 0;
    var k = /^[a-z]$/i.test(e.key) ? e.key.toLowerCase() : ({ KeyN: 'n', KeyP: 'p' })[e.code];
    return k === 'n' ? 1 : k === 'p' ? -1 : 0;
  }

  // ⌃D ⌃U move half a window, as in vim.
  function ctrlHalf(e) {
    if (!e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return 0;
    var k = /^[a-z]$/i.test(e.key) ? e.key.toLowerCase() : ({ KeyD: 'd', KeyU: 'u' })[e.code];
    return k === 'd' ? 1 : k === 'u' ? -1 : 0;
  }

  // ---- row cursor (j k) --------------------------------------------------
  var cursor = -1;
  function rows() { return $$('[data-row]').filter(function (r) { return r.offsetParent !== null; }); }
  function setCursor(i) {
    var rs = rows();
    if (!rs.length) return;
    i = Math.max(0, Math.min(rs.length - 1, i));
    rs.forEach(function (r) { r.classList.remove('pc-cur'); });
    rs[i].classList.add('pc-cur');
    rs[i].scrollIntoView({ block: 'nearest' });
    cursor = i;
    var h = $('#keyhints');
    if (h) h.textContent = rs[i].getAttribute('data-hint') || h.getAttribute('data-default') || '';
  }
  function currentRow() { var rs = rows(); return cursor >= 0 ? rs[cursor] : null; }
  function dropCursor() {
    rows().forEach(function (r) { r.classList.remove('pc-cur'); });
    cursor = -1;
    var h = $('#keyhints');
    if (h) h.textContent = h.getAttribute('data-default') || '';
  }

  function firstField() {
    return $$('#main input, #main textarea, #main select, #main .cm-content').filter(function (f) {
      return f.offsetParent !== null && !f.disabled && !f.closest('dialog') &&
        !/^(hidden|checkbox|radio|submit|button|reset|file|image)$/.test(f.type || '');
    })[0];
  }

  var dirty = false, leaveAt = 0;
  function cancelLink() {
    return $$('[data-cancel]').filter(function (a) { return a.offsetParent !== null && !a.closest('dialog'); })[0];
  }

  function pageKey(k) {
    var el = $('[data-key="' + escKey(k) + '"]:not([data-row-only])');
    return el && el.offsetParent !== null ? el : null;
  }

  // ---- g + letter --------------------------------------------------------
  var pendingG = false, gTimer, hintBeforeG = null;
  function setPending(on) {
    var w = $('#whichkey'), h = $('#keyhints');
    if (on && !pendingG && h && w) {
      hintBeforeG = h.textContent;
      h.textContent = w.getAttribute('data-pending-hint') || hintBeforeG;
    } else if (!on && pendingG && h && hintBeforeG !== null) {
      h.textContent = hintBeforeG;
      hintBeforeG = null;
    }
    pendingG = on;
    if (w) w.classList.toggle('hidden', !on);
    clearTimeout(gTimer);
    if (on) gTimer = setTimeout(function () { setPending(false); }, 1800);
  }

  // ---- pop-ups -----------------------------------------------------------
  var pal = null, palMode = 'all', palItems = [], palIdx = 0, palTimer, palSeq = 0;

  function actionItems() {
    var seen = {};
    return $$('[data-action]').map(function (el) {
      if (el.disabled) return null;
      var id = el.getAttribute('data-action');
      if (seen[id]) return null;
      seen[id] = 1;
      return { title: el.getAttribute('data-action-label') || el.textContent.trim(), meta: el.getAttribute('data-key') || '', el: el, kind: 'action' };
    }).filter(Boolean);
  }

  function openPalette(mode) {
    pal = pal || $('#palette');
    if (!pal) return;
    closeKeys();
    palMode = mode;
    pal.classList.remove('hidden');
    var input = $('#pal-input');
    input.value = '';
    $('#pal-prompt').textContent = mode === 'act' ? ':' : '/';
    input.focus();
    refreshPalette();
  }
  function closePalette() {
    if (pal && !pal.classList.contains('hidden')) {
      pal.classList.add('hidden');
      document.activeElement && document.activeElement.blur && document.activeElement.blur();
      return true;
    }
    return false;
  }

  function refreshPalette() {
    var q = $('#pal-input').value.trim().toLowerCase();
    var acts = actionItems().filter(function (a) { return !q || a.title.toLowerCase().indexOf(q) >= 0; });
    var seq = ++palSeq;
    renderPalette([], acts);
    if (palMode === 'act') return;
    clearTimeout(palTimer);
    palTimer = setTimeout(function () {
      fetch('/search?q=' + encodeURIComponent(q), { credentials: 'same-origin', headers: { 'HX-Request': 'true' } })
        .then(function (r) { return r.ok ? r.text() : ''; })
        .then(function (html) {
          if (seq !== palSeq) return;
          var doc = new DOMParser().parseFromString(html, 'text/html');
          var hits = $$('a[href]', doc).map(function (a) {
            return { title: a.textContent.trim(), meta: a.getAttribute('data-meta') || '', href: a.getAttribute('href'), kind: 'goto' };
          });
          renderPalette(hits, acts);
        })
        .catch(function () { renderPalette([], acts); });
    }, 90);
  }

  function renderPalette(hits, acts) {
    var list = $('#pal-list');
    list.textContent = '';
    palItems = [];
    function group(title, items) {
      if (!items.length) return;
      var g = document.createElement('div');
      g.className = 'pal-group';
      g.textContent = title;
      list.appendChild(g);
      items.forEach(function (it) {
        var row = document.createElement('div');
        row.className = 'pal-row pc-row';
        row.setAttribute('role', 'option');
        var c = document.createElement('span'); c.className = 'caret'; c.setAttribute('aria-hidden', 'true'); c.textContent = '›';
        var t = document.createElement('span'); t.className = 'bold'; t.textContent = it.title;
        var m = document.createElement('span'); m.className = 'meta'; m.textContent = it.meta;
        row.appendChild(c); row.appendChild(t); row.appendChild(m);
        row.addEventListener('mousedown', function (e) { e.preventDefault(); });
        row.addEventListener('click', function () { runItem(it); });
        it.row = row;
        list.appendChild(row);
        palItems.push(it);
      });
    }
    if (palMode !== 'act') group(pal.getAttribute('data-t-goto'), hits);
    group(pal.getAttribute('data-t-actions'), acts);
    if (!palItems.length) {
      var p = document.createElement('p');
      p.textContent = pal.getAttribute('data-t-none');
      p.className = 'pal-group';
      list.appendChild(p);
    }
    palIdx = 0;
    markPalette();
  }
  function markPalette() {
    palItems.forEach(function (it, i) { it.row.classList.toggle('pc-cur', i === palIdx); });
    if (palItems[palIdx]) palItems[palIdx].row.scrollIntoView({ block: 'nearest' });
  }
  function runItem(it) {
    closePalette();
    if (it.kind === 'goto') { window.location.href = it.href; return; }
    it.el.click();
  }

  var keysOpen = null;
  function openKeys() {
    if (keysOpen) return;
    var t = $('#keys-template');
    if (!t) return;
    closePalette();
    document.body.appendChild(t.content.cloneNode(true));
    keysOpen = $('#keys-sheet');
    keysOpen.addEventListener('mousedown', function (e) { if (e.target === keysOpen) closeKeys(); });
    $('[data-keys-close]', keysOpen).addEventListener('click', closeKeys);
  }
  function closeKeys() {
    if (!keysOpen) return false;
    keysOpen.remove(); keysOpen = null;
    return true;
  }

  // ---- code editors: Full screen -------------------------------------------
  function codeFull() { var a = $('#app'); return !!a && a.classList.contains('code-full'); }
  function setCodeFull(on) {
    var a = $('#app');
    if (!a) return;
    a.classList.toggle('code-full', on);
    $$('[data-code-full]').forEach(function (b) {
      b.setAttribute('aria-pressed', on ? 'true' : 'false');
      b.textContent = b.getAttribute(on ? 'data-t-less' : 'data-t-more');
    });
    window.scrollTo(0, 0);
    var hb = $('[data-code-full]');
    if (on && hb) say(hb.getAttribute('data-t-hint'));
  }

  // ---- bulk actions of the server list -------------------------------------
  function bulkFormOf(el) {
    if (!el || !el.getAttribute) return null;
    var id = el.getAttribute('form');
    return id ? document.getElementById(id) : (el.closest ? el.closest('form[data-bulk]') : null);
  }
  function shouldMarkDirty(t) {
    if (!t || !t.closest || !t.closest('#main') || t.closest('.filter-form')) return false;
    var bf = bulkFormOf(t);
    return !(bf && bf.hasAttribute('data-bulk'));
  }
  function refreshBulk(form) {
    var boxes = $$('input[name="server"][form="' + form.id + '"]');
    var on = boxes.filter(function (b) { return b.checked; });
    form.setAttribute('data-bulk-empty', on.length ? 'false' : 'true');
    var cnt = $('[data-bulk-count]', form);
    if (cnt) cnt.textContent = String(on.length);
    var allBox = $('input[data-bulk-all][form="' + form.id + '"]') || $('input[data-bulk-all]', form);
    if (allBox) {
      allBox.checked = boxes.length > 0 && on.length === boxes.length;
      allBox.indeterminate = on.length > 0 && on.length < boxes.length;
    }
    var reason = !on.length ? form.getAttribute('data-reason-none') :
      on.some(function (b) { return b.getAttribute('data-state') !== 'active'; }) ? form.getAttribute('data-reason-state') : '';
    $$('[data-bulk-action]', form).forEach(function (btn) {
      btn.disabled = !!reason;
      if (reason) btn.setAttribute('title', reason); else btn.removeAttribute('title');
    });
  }

  // ---- clicks, inputs, changes ---------------------------------------------
  document.addEventListener('click', function (e) {
    if (pal && !pal.classList.contains('hidden') && e.target === pal) closePalette();
    var t = e.target.closest ? e.target.closest('[data-code-full],[data-open-palette],[data-drawer-toggle],[data-dialog-open],[data-dialog-close],[data-copy],[data-copy-from],[data-switch],[data-bulk-clear],[data-preset]') : null;
    if (!t) return;
    if (t.hasAttribute('data-code-full')) { setCodeFull(!codeFull()); return; }
    if (t.hasAttribute('data-open-palette')) { openPalette(t.getAttribute('data-open-palette')); return; }
    if (t.hasAttribute('data-drawer-toggle')) { document.body.classList.toggle('drawer-open'); return; }
    if (t.hasAttribute('data-dialog-open')) {
      var d = document.getElementById(t.getAttribute('data-dialog-open'));
      if (d && d.showModal) d.showModal();
      return;
    }
    if (t.hasAttribute('data-dialog-close')) {
      var dd = t.closest('dialog');
      if (dd) dd.close();
      return;
    }
    if (t.hasAttribute('data-copy-from')) {
      var src = $(t.getAttribute('data-copy-from'));
      if (src && navigator.clipboard) navigator.clipboard.writeText(Array.prototype.map.call(src.children, function (r) { return r.textContent; }).join('\n')).then(function () { say('Copied'); });
      return;
    }
    if (t.hasAttribute('data-copy')) {
      var v = t.getAttribute('data-copy');
      if (navigator.clipboard) navigator.clipboard.writeText(v).then(function () { say(($('#palette') || {getAttribute: function () {}}).getAttribute('data-t-copied') || 'Copied'); });
      return;
    }
    if (t.hasAttribute('data-switch')) {
      var input = document.getElementById(t.getAttribute('data-switch'));
      var on = t.getAttribute('aria-checked') !== 'true';
      t.setAttribute('aria-checked', on ? 'true' : 'false');
      if (input) input.value = on ? 'true' : 'false';
      return;
    }
    if (t.hasAttribute('data-bulk-clear')) {
      var f = bulkFormOf(t);
      if (!f) return;
      $$('input[name="server"][form="' + f.id + '"]').forEach(function (b) { b.checked = false; });
      refreshBulk(f);
      var allBox = $('input[data-bulk-all][form="' + f.id + '"]') || $('input[data-bulk-all]', f);
      if (allBox) allBox.focus();
      return;
    }
    if (t.hasAttribute('data-preset') && t.form) {
      t.getAttribute('data-preset').split(',').forEach(function (pair) {
        var kv = pair.split('='), sel = $('select[name="level.' + kv[0] + '"]', t.form);
        if (sel) sel.value = kv[1];
      });
    }
  });

  function slug(name) {
    var s = name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '');
    return s.length > 63 ? s.slice(0, 63).replace(/-+$/, '') : s;
  }

  document.addEventListener('input', function (e) {
    var t = e.target;
    if (shouldMarkDirty(t)) dirty = true;
    if (t.id === 'pal-input') {
      if (palMode === 'all' && t.value.charAt(0) === ':') { palMode = 'act'; t.value = t.value.slice(1); $('#pal-prompt').textContent = ':'; }
      refreshPalette();
      return;
    }
    if (t.hasAttribute && t.hasAttribute('data-confirm-name')) {
      var dlg = t.closest('dialog') || t.closest('form');
      var btn = dlg && $('[data-confirm-submit]', dlg);
      if (btn) btn.disabled = t.value !== t.getAttribute('data-confirm-name');
    }
    if (t.id) {
      $$('[data-slug-of="' + t.id + '"]').forEach(function (el) {
        var n = t.value.trim().toLowerCase(), keep = el.getAttribute('data-slug-keep');
        var out = keep && new RegExp(keep).test(n) ? n : slug(n);
        out = out || el.getAttribute('data-slug-empty') || '';
        if (el.tagName === 'INPUT') el.placeholder = out; else el.textContent = out;
      });
    }
  });

  document.addEventListener('change', function (e) {
    var t = e.target;
    if (!t || !t.getAttribute) return;
    if (t.hasAttribute('data-auto-submit') && t.form) { submitForm(t.form); return; }
    if (shouldMarkDirty(t)) dirty = true;
    if (t.hasAttribute('data-bulk-all')) {
      var f = bulkFormOf(t);
      if (!f) return;
      $$('input[name="server"][form="' + f.id + '"]').forEach(function (b) { b.checked = t.checked; });
      refreshBulk(f);
    } else if (t.name === 'server' && t.getAttribute('form')) {
      var form = document.getElementById(t.getAttribute('form'));
      if (form && form.hasAttribute('data-bulk')) refreshBulk(form);
    } else if (t.matches && t.matches('input[data-pick]')) {
      var out = t.form && $('[data-pick-count]', t.form);
      if (out) out.textContent = String($$('input[data-pick]:checked', t.form).length);
    }
    syncDepends();
  });

  // ---- keyboard ----------------------------------------------------------
  document.addEventListener('keydown', function (e) {
    var k = e.key;

    if (pal && !pal.classList.contains('hidden')) {
      if (k === 'Escape') { closePalette(); e.preventDefault(); }
      else if (k === 'ArrowDown' || ctrlStep(e) > 0) { palIdx = Math.min(palItems.length - 1, palIdx + 1); markPalette(); e.preventDefault(); }
      else if (k === 'ArrowUp' || ctrlStep(e) < 0) { palIdx = Math.max(0, palIdx - 1); markPalette(); e.preventDefault(); }
      else if (k === 'Enter') { if (palItems[palIdx]) runItem(palItems[palIdx]); e.preventDefault(); }
      else if (k === 'Backspace' && e.target.id === 'pal-input' && e.target.value === '' && palMode === 'act') {
        palMode = 'all'; $('#pal-prompt').textContent = '/'; refreshPalette(); e.preventDefault();
      }
      return;
    }

    if (k === 'Escape') {
      if (closeKeys()) { e.preventDefault(); return; }
      var esc = $('[data-esc]');
      if (esc && esc.offsetParent !== null && !typing(e.target)) { esc.click(); e.preventDefault(); return; }
      if (document.body.classList.contains('drawer-open')) { document.body.classList.remove('drawer-open'); return; }
      if (typing(e.target)) { e.target.blur(); setPending(false); return; }
      if (pendingG) { setPending(false); return; }
      if (e.target.closest && e.target.closest('dialog')) return;
      if (currentRow()) { dropCursor(); e.preventDefault(); return; }
      if (codeFull()) { setCodeFull(false); e.preventDefault(); return; }
      var cancel = cancelLink();
      if (cancel) {
        e.preventDefault();
        if (dirty && Date.now() - leaveAt > 2000) {
          leaveAt = Date.now();
          say(($('#keyline') || cancel).getAttribute('data-t-unsaved') || '');
          return;
        }
        window.location.href = cancel.getAttribute('href');
      }
      return;
    }

    if (k === 'Enter' && (e.metaKey || e.ctrlKey)) {
      var f = e.target.closest && e.target.closest('form');
      if (f) { f.requestSubmit(); e.preventDefault(); }
      return;
    }

    var step = ctrlStep(e);
    if (step) {
      if (typing(e.target) || (e.target.closest && e.target.closest('dialog')) || !rows().length) return;
      setPending(false);
      setCursor(step > 0 ? cursor + 1 : cursor < 0 ? 0 : cursor - 1);
      e.preventDefault();
      return;
    }

    var half = ctrlHalf(e);
    if (half) {
      if (typing(e.target) || (e.target.closest && e.target.closest('dialog'))) return;
      setPending(false);
      var rs = rows();
      if (rs.length) setCursor(cursor + half * Math.max(1, Math.floor(window.innerHeight / 2 / Math.max(1, rs[0].offsetHeight))));
      else window.scrollBy(0, half * Math.round(window.innerHeight / 2));
      e.preventDefault();
      return;
    }

    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (typing(e.target) || (e.target.closest && e.target.closest('dialog'))) return;

    if (pendingG) {
      setPending(false);
      if (k === 'g') { if (rows().length) setCursor(0); else window.scrollTo(0, 0); e.preventDefault(); return; }
      var a = $('[data-go-key="' + escKey(k) + '"]');
      if (a) { window.location.href = a.getAttribute('href'); e.preventDefault(); }
      return;
    }

    switch (k) {
      case '/': openPalette('all'); e.preventDefault(); return;
      case ':': openPalette('act'); e.preventDefault(); return;
      case '?': openKeys(); e.preventDefault(); return;
      case 'g': setPending(true); e.preventDefault(); return;
      case 'j': case 'ArrowDown': if (rows().length) { setCursor(cursor + 1); e.preventDefault(); } return;
      case 'k': case 'ArrowUp': if (rows().length) { setCursor(cursor < 0 ? 0 : cursor - 1); e.preventDefault(); } return;
      case 'f': { var lg = $('#log'); if (lg) { setFollow(lg, !follow); say(lg.getAttribute(follow ? 'data-t-follow-on' : 'data-t-follow-off')); e.preventDefault(); } return; }
      case 'G': {
        var l2 = $('#log');
        if (rows().length) setCursor(rows().length - 1);
        else if (l2) setFollow(l2, true);
        else window.scrollTo(0, document.documentElement.scrollHeight);
        e.preventDefault();
        return;
      }
      case 'i': { var fi = firstField(); if (fi) { fi.focus(); e.preventDefault(); } return; }
      case 'Enter': {
        var r = currentRow();
        if (r) {
          var href = r.getAttribute('data-href');
          if (href) { window.location.href = href; e.preventDefault(); }
          else if (r.hasAttribute('data-enter')) { r.click(); e.preventDefault(); }
        }
        return;
      }
      case '[': case ']': {
        var links = $$('.settings-nav a');
        var at = links.findIndex(function (l) { return l.getAttribute('aria-current') === 'page'; });
        if (at >= 0) {
          var n = links[at + (k === ']' ? 1 : -1)];
          if (n) { window.location.href = n.getAttribute('href'); e.preventDefault(); }
        }
        return;
      }
    }

    if (k.length === 1) {
      var row = currentRow();
      var el = row && $('[data-key="' + escKey(k) + '"]', row);
      if (el && el.offsetParent !== null) { el.click(); e.preventDefault(); return; }
      if (row && (k === 'x' || k === 'e')) {
        var to = row.getAttribute('data-href') || row.getAttribute('href');
        if (to && (row.getAttribute('data-page-keys') || '').split(' ').indexOf(k) >= 0) { window.location.href = to + '#key-' + k; e.preventDefault(); }
        return;
      }
      el = pageKey(k);
      if (el) { el.click(); e.preventDefault(); }
    }
  });

  // ---- log box (#log) and live stream --------------------------------------
  var follow = true;
  function logAtEnd(l) { return l.scrollHeight - l.scrollTop - l.clientHeight < 4; }
  function showFollow(on) { var c = $('[data-log-follow]'); if (c) c.checked = on; }
  function setFollow(l, on) { follow = on; showFollow(on); if (on) l.scrollTop = l.scrollHeight; }
  function logTools(l) {
    var b = $('[data-log-expand]'), sec = l.closest('.jobmain');
    if (b) b.classList.toggle('hidden', !(sec && sec.classList.contains('log-full')) && l.scrollHeight <= l.clientHeight);
  }
  (function () {
    var log = $('#log');
    if (!log) return;
    log.scrollTop = log.scrollHeight;
    logTools(log);
    log.addEventListener('scroll', function () {
      var end = logAtEnd(log);
      if (end !== follow) { follow = end; showFollow(end); }
    }, { passive: true });
    document.addEventListener('change', function (e) {
      if (e.target.matches && e.target.matches('[data-log-follow]')) setFollow(log, e.target.checked);
    });
    document.addEventListener('click', function (e) {
      var b = e.target.closest && e.target.closest('[data-log-expand]'), sec = log.closest('.jobmain');
      if (!b || !sec) return;
      var full = sec.classList.toggle('log-full');
      b.setAttribute('aria-pressed', full ? 'true' : 'false');
      b.textContent = b.getAttribute(full ? 'data-t-less' : 'data-t-more');
      if (follow) log.scrollTop = log.scrollHeight;
      if (full) sec.scrollIntoView({ block: 'start' });
      logTools(log);
    });
    window.addEventListener('resize', function () { logTools(log); });

    if (!log.hasAttribute('data-stream') || !window.EventSource) return;
    var es = new EventSource(log.getAttribute('data-stream'));
    var fl = $('[data-log-follow]');
    if (fl) fl.closest('label').classList.remove('hidden');
    function swap(id, html) {
      var old = document.getElementById(id);
      if (!old) return;
      var t = document.createElement('template');
      t.innerHTML = html;
      if (t.content.firstElementChild) old.replaceWith(t.content.firstElementChild);
    }
    es.addEventListener('line', function (e) {
      log.insertAdjacentHTML('beforeend', e.data);
      if (follow) log.scrollTop = log.scrollHeight;
      logTools(log);
    });
    es.addEventListener('steps', function (e) { swap('job-steps', e.data); });
    es.addEventListener('info', function (e) { var n = $('#job-log-info'); if (n) n.textContent = e.data; });
    es.addEventListener('state', function (e) { swap('job-head', e.data); });
    es.addEventListener('done', function () {
      es.close();
      if (fl) fl.closest('label').classList.add('hidden');
      if (log.hasAttribute('data-reload-on-done')) setTimeout(function () { window.location.reload(); }, 600);
    });
  })();

  // ---- Settings' tab strip fade & mobile Notifications groups --------------
  (function () {
    var nav = $('.settings-nav');
    if (nav) {
      function ends() {
        var over = nav.scrollWidth - nav.clientWidth > 1;
        nav.classList.toggle('more-start', over && nav.scrollLeft > 1);
        nav.classList.toggle('more-end', over && nav.scrollLeft < nav.scrollWidth - nav.clientWidth - 1);
      }
      var cur = $('a[aria-current="page"]', nav);
      if (cur && nav.scrollWidth > nav.clientWidth) {
        var n = nav.getBoundingClientRect(), c = cur.getBoundingClientRect();
        nav.scrollLeft += c.left - n.left - (n.width - c.width) / 2;
      }
      ends();
      nav.addEventListener('scroll', ends, { passive: true });
      window.addEventListener('resize', ends);
    }
    var groups = $$('details.rules');
    if (groups.length && window.matchMedia && window.matchMedia('(max-width: 760px)').matches) {
      var at = location.hash && document.getElementById(location.hash.slice(1));
      groups.forEach(function (g) { if (!at || !g.contains(at)) g.open = false; });
    }
  })();

  // ---- htmx hooks ----------------------------------------------------------
  document.addEventListener('htmx:responseError', function (e) {
    var x = e.detail && e.detail.xhr;
    if (!x || x.status !== 403) return;
    var p = new DOMParser().parseFromString(x.responseText || '', 'text/html').querySelector('.forbidden');
    if (p) say(p.textContent);
  });

  document.addEventListener('htmx:afterSwap', function () {
    cursor = -1;
    var c = $('[data-cursor]');
    if (c) { var at = rows().indexOf(c); if (at >= 0) setCursor(at); }
    var d = $('dialog[data-autoopen]');
    if (d) { d.removeAttribute('data-autoopen'); if (d.showModal && !d.open) d.showModal(); }
    if ($('[data-ed-stale]')) {
      $$('[form="draft-form"][type="submit"],[form="sr-form"][type="submit"],[data-action="tpl.validate"]').forEach(function (el) { el.disabled = true; });
    }
    syncDepends();
  });

  document.addEventListener('htmx:afterSettle', function (e) {
    var cfg = e.detail && e.detail.requestConfig, t = e.detail && e.detail.target;
    if (!cfg || !cfg.elt || !cfg.elt.hasAttribute || !cfg.elt.hasAttribute('data-reveal') || e.target !== t || !t.isConnected) return;
    var keys = $('#keyline'), bottom = window.innerHeight - (keys ? keys.offsetHeight : 0), r = t.getBoundingClientRect();
    if (r.top < 0 || r.top + Math.min(r.height, 160) > bottom) {
      var still = window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
      t.scrollIntoView({ block: 'start', behavior: still ? 'auto' : 'smooth' });
    }
    if (t.hasAttribute('tabindex')) t.focus({ preventScroll: true });
  });

  // ---- sortable lists ------------------------------------------------------
  var dragged = null, startOrder = '';
  function sortOrder(list) {
    return $$('[data-sort-id]', list).map(function (r) { return r.getAttribute('data-sort-id'); }).join(',');
  }
  document.addEventListener('mousedown', function (e) {
    if (e.target.tagName === 'DIALOG' && e.target.open) {
      var r = e.target.getBoundingClientRect();
      if (e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom) e.target.close();
      return;
    }
    var h = e.target.closest && e.target.closest('[data-sort-handle]');
    if (h) { var row = h.closest('[data-sort-id]'); if (row) row.setAttribute('draggable', 'true'); }
  });
  document.addEventListener('dragstart', function (e) {
    var r = e.target.closest && e.target.closest('[data-sortable] [data-sort-id][draggable]');
    if (!r) return;
    dragged = r;
    startOrder = sortOrder(r.closest('[data-sortable]'));
    r.classList.add('dragging');
    if (e.dataTransfer) { e.dataTransfer.effectAllowed = 'move'; e.dataTransfer.setData('text/plain', r.getAttribute('data-sort-id')); }
  });
  document.addEventListener('dragover', function (e) {
    if (!dragged) return;
    var over = e.target.closest && e.target.closest('[data-sort-id]');
    if (!over || over === dragged || over.parentNode !== dragged.parentNode) return;
    e.preventDefault();
    var b = over.getBoundingClientRect();
    over.parentNode.insertBefore(dragged, e.clientY > b.top + b.height / 2 ? over.nextSibling : over);
  });
  function dropped() {
    if (!dragged) return;
    var r = dragged, list = r.closest('[data-sortable]');
    dragged = null;
    r.classList.remove('dragging');
    r.removeAttribute('draggable');
    if (!list) return;
    var order = sortOrder(list);
    if (order === startOrder) return;
    var form = $('form[data-sortable-form]', list.parentNode) || $('form[data-sortable-form]');
    if (!form) return;
    $('input[name="order"]', form).value = order;
    submitForm(form);
  }
  document.addEventListener('drop', function (e) { if (dragged) { e.preventDefault(); dropped(); } });
  document.addEventListener('dragend', dropped);

  // ---- dependent fields & repeatable rows ----------------------------------
  function syncDepends() {
    $$('[data-depends]').forEach(function (el) {
      var name = el.getAttribute('data-depends'), want = el.getAttribute('data-when');
      var all = $$('[name="' + name + '"]', el.closest('form') || document);
      var chosen = all.filter(function (i) {
        return i.tagName === 'SELECT' ? i.value === want : i.checked && i.value === want;
      })[0];
      var on = all.length === 0 || !!chosen;
      el.classList.toggle('hidden', !on);
      $$('input, select, textarea', el).forEach(function (f) { f.disabled = !on; });
    });
  }

  function clearEntry(entry) {
    $$('input', entry).forEach(function (i) { i.value = ''; i.removeAttribute('aria-invalid'); });
    $$('.err', entry).forEach(function (el) { el.remove(); });
  }
  var addrRows = $('#addr-rows');
  if (addrRows) {
    var addAddr = $('[data-addr-add]');
    if (addAddr) addAddr.addEventListener('click', function () {
      var entries = $$('[data-addr-entry]', addrRows);
      if (!entries.length) return;
      var entry = entries[entries.length - 1].cloneNode(true);
      clearEntry(entry);
      addrRows.appendChild(entry);
      var first = $('input', entry);
      if (first) first.focus();
    });
    addrRows.addEventListener('click', function (e) {
      var rm = e.target.closest && e.target.closest('[data-addr-remove]');
      var entry = rm && rm.closest('[data-addr-entry]');
      if (!entry) return;
      if ($$('[data-addr-entry]', addrRows).length === 1) {
        clearEntry(entry);
        var first = $('input', entry);
        if (first) first.focus();
      } else {
        entry.remove();
      }
    });
  }

  document.addEventListener('DOMContentLoaded', function () {
    var m = /^#key-([a-z])$/.exec(window.location.hash);
    if (m) {
      history.replaceState(null, '', window.location.pathname + window.location.search);
      var el = pageKey(m[1]);
      if (el) el.click();
    }
    var f = $('form[data-bulk]');
    if (f) refreshBulk(f);
    syncDepends();
  });
})();
