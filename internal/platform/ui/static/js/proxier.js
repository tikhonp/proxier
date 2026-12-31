// Proxier's keymap, search pop-up, keys sheet, dialogs and small widgets (CSP-safe, no inline handlers).
(function () {
  'use strict';
  document.documentElement.classList.add('js');

  var $ = function (sel, root) { return (root || document).querySelector(sel); };
  var $$ = function (sel, root) { return Array.prototype.slice.call((root || document).querySelectorAll(sel)); };
  var attr = function (el, k) { return el && el.getAttribute ? el.getAttribute(k) : null; };
  var has = function (el, k) { return !!(el && el.hasAttribute && el.hasAttribute(k)); };
  var closest = function (el, sel) { return el && el.closest ? el.closest(sel) : null; };
  var on = function (el, ev, fn, opt) { el.addEventListener(ev, fn, opt); };
  var escKey = function (k) { return window.CSS && CSS.escape ? CSS.escape(k) : k; };
  var submitForm = function (f) { if (f.requestSubmit) f.requestSubmit(); else f.submit(); };
  var mk = function (tag, cls, txt) { var e = document.createElement(tag); if (cls) e.className = cls; if (txt != null) e.textContent = txt; return e; };

  var msgTimer, cursor = -1, dirty = false, leaveAt = 0, pendingG = false, gTimer, hintBeforeG = null;
  var pal = null, palMode = 'all', palItems = [], palIdx = 0, palTimer, palSeq = 0, keysOpen = null, follow = true;

  function say(text) {
    var m = $('#keymsg'), h = $('#keyhints');
    if (!m) return;
    m.textContent = text; m.classList.remove('hidden');
    if (h) h.classList.add('hidden');
    clearTimeout(msgTimer);
    msgTimer = setTimeout(function () { m.classList.add('hidden'); if (h) h.classList.remove('hidden'); }, 3200);
  }
  function typing(el) { return !!el && (/^(INPUT|TEXTAREA|SELECT)$/.test(el.tagName) || !!el.isContentEditable); }
  function ctrlStep(e) {
    if (!e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return 0;
    var k = /^[a-z]$/i.test(e.key) ? e.key.toLowerCase() : ({ KeyN: 'n', KeyP: 'p' })[e.code];
    return k === 'n' ? 1 : k === 'p' ? -1 : 0;
  }
  function ctrlHalf(e) {
    if (!e.ctrlKey || e.metaKey || e.altKey || e.shiftKey) return 0;
    var k = /^[a-z]$/i.test(e.key) ? e.key.toLowerCase() : ({ KeyD: 'd', KeyU: 'u' })[e.code];
    return k === 'd' ? 1 : k === 'u' ? -1 : 0;
  }

  var rows = function () { return $$('[data-row]').filter(function (r) { return r.offsetParent !== null; }); };
  function setCursor(i) {
    var rs = rows(), h = $('#keyhints');
    if (!rs.length) return;
    i = Math.max(0, Math.min(rs.length - 1, i));
    rs.forEach(function (r) { r.classList.remove('pc-cur'); });
    rs[i].classList.add('pc-cur');
    rs[i].scrollIntoView({ block: 'nearest' });
    cursor = i;
    if (h) h.textContent = attr(rs[i], 'data-hint') || attr(h, 'data-default') || '';
  }
  function currentRow() { var rs = rows(); return cursor >= 0 ? rs[cursor] : null; }
  function dropCursor() {
    rows().forEach(function (r) { r.classList.remove('pc-cur'); });
    cursor = -1;
    var h = $('#keyhints'); if (h) h.textContent = attr(h, 'data-default') || '';
  }
  function firstField() {
    return $$('#main input, #main textarea, #main select, #main .cm-content').filter(function (f) {
      return f.offsetParent !== null && !f.disabled && !f.closest('dialog') && !/^(hidden|checkbox|radio|submit|button|reset|file|image)$/.test(f.type || '');
    })[0];
  }
  function cancelLink() { return $$('[data-cancel]').filter(function (a) { return a.offsetParent !== null && !a.closest('dialog'); })[0]; }
  function pageKey(k) { var el = $('[data-key="' + escKey(k) + '"]:not([data-row-only])'); return el && el.offsetParent !== null ? el : null; }

  function setPending(on) {
    var w = $('#whichkey'), h = $('#keyhints');
    if (on && !pendingG && h && w) { hintBeforeG = h.textContent; h.textContent = w.getAttribute('data-pending-hint') || hintBeforeG; }
    else if (!on && pendingG && h && hintBeforeG !== null) { h.textContent = hintBeforeG; hintBeforeG = null; }
    pendingG = on;
    if (w) w.classList.toggle('hidden', !on);
    clearTimeout(gTimer);
    if (on) gTimer = setTimeout(function () { setPending(false); }, 1800);
  }

  function actionItems() {
    var seen = {};
    return $$('[data-action]').map(function (el) {
      var id = attr(el, 'data-action');
      if (el.disabled || seen[id]) return null;
      seen[id] = 1;
      return { title: attr(el, 'data-action-label') || el.textContent.trim(), meta: attr(el, 'data-key') || '', el: el, kind: 'action' };
    }).filter(Boolean);
  }
  function openPalette(mode) {
    if (!(pal = pal || $('#palette'))) return;
    closeKeys(); palMode = mode; pal.classList.remove('hidden');
    var input = $('#pal-input'); input.value = ''; $('#pal-prompt').textContent = mode === 'act' ? ':' : '/'; input.focus();
    refreshPalette();
  }
  function closePalette() {
    if (!pal || pal.classList.contains('hidden')) return false;
    pal.classList.add('hidden');
    if (document.activeElement && document.activeElement.blur) document.activeElement.blur();
    return true;
  }
  function refreshPalette() {
    var q = $('#pal-input').value.trim().toLowerCase(), seq = ++palSeq;
    var acts = actionItems().filter(function (a) { return !q || a.title.toLowerCase().indexOf(q) >= 0; });
    renderPalette([], acts);
    if (palMode === 'act') return;
    clearTimeout(palTimer);
    palTimer = setTimeout(function () {
      fetch('/search?q=' + encodeURIComponent(q), { credentials: 'same-origin', headers: { 'HX-Request': 'true' } })
        .then(function (r) { return r.ok ? r.text() : ''; })
        .then(function (html) {
          if (seq !== palSeq) return;
          renderPalette($$('a[href]', new DOMParser().parseFromString(html, 'text/html')).map(function (a) {
            return { title: a.textContent.trim(), meta: attr(a, 'data-meta') || '', href: attr(a, 'href'), kind: 'goto' };
          }), acts);
        }).catch(function () { renderPalette([], acts); });
    }, 90);
  }
  function renderPalette(hits, acts) {
    var list = $('#pal-list'); list.textContent = ''; palItems = [];
    function group(title, items) {
      if (!items.length) return;
      list.appendChild(mk('div', 'pal-group', title));
      items.forEach(function (it) {
        var row = mk('div', 'pal-row pc-row'), c = mk('span', 'caret', '›');
        row.setAttribute('role', 'option'); c.setAttribute('aria-hidden', 'true');
        row.append(c, mk('span', 'bold', it.title), mk('span', 'meta', it.meta));
        on(row, 'mousedown', function (e) { e.preventDefault(); });
        on(row, 'click', function () { runItem(it); });
        it.row = row; list.appendChild(row); palItems.push(it);
      });
    }
    if (palMode !== 'act') group(attr(pal, 'data-t-goto'), hits);
    group(attr(pal, 'data-t-actions'), acts);
    if (!palItems.length) list.appendChild(mk('p', 'pal-group', attr(pal, 'data-t-none')));
    palIdx = 0; markPalette();
  }
  function markPalette() {
    palItems.forEach(function (it, i) { it.row.classList.toggle('pc-cur', i === palIdx); });
    if (palItems[palIdx]) palItems[palIdx].row.scrollIntoView({ block: 'nearest' });
  }
  function runItem(it) { closePalette(); if (it.kind === 'goto') window.location.href = it.href; else it.el.click(); }
  function openKeys() {
    var t = !keysOpen && $('#keys-template');
    if (!t) return;
    closePalette(); document.body.appendChild(t.content.cloneNode(true));
    keysOpen = $('#keys-sheet');
    on(keysOpen, 'mousedown', function (e) { if (e.target === keysOpen) closeKeys(); });
    on($('[data-keys-close]', keysOpen), 'click', closeKeys);
  }
  function closeKeys() { if (!keysOpen) return false; keysOpen.remove(); keysOpen = null; return true; }

  function codeFull() { var a = $('#app'); return !!a && a.classList.contains('code-full'); }
  function setCodeFull(on) {
    var a = $('#app'); if (!a) return;
    a.classList.toggle('code-full', on);
    $$('[data-code-full]').forEach(function (b) { b.setAttribute('aria-pressed', on ? 'true' : 'false'); b.textContent = attr(b, on ? 'data-t-less' : 'data-t-more'); });
    window.scrollTo(0, 0);
    var hb = $('[data-code-full]'); if (on && hb) say(attr(hb, 'data-t-hint'));
  }

  function bulkFormOf(el) { var id = attr(el, 'form'); return id ? document.getElementById(id) : closest(el, 'form[data-bulk]'); }
  function shouldMarkDirty(t) {
    if (!closest(t, '#main') || closest(t, '.filter-form')) return false;
    var bf = bulkFormOf(t); return !(bf && has(bf, 'data-bulk'));
  }
  function refreshBulk(form) {
    var boxes = $$('input[name="server"][form="' + form.id + '"]'), checked = boxes.filter(function (b) { return b.checked; });
    form.setAttribute('data-bulk-empty', checked.length ? 'false' : 'true');
    var cnt = $('[data-bulk-count]', form); if (cnt) cnt.textContent = String(checked.length);
    var allBox = $('input[data-bulk-all][form="' + form.id + '"]') || $('input[data-bulk-all]', form);
    if (allBox) { allBox.checked = boxes.length > 0 && checked.length === boxes.length; allBox.indeterminate = checked.length > 0 && checked.length < boxes.length; }
    var reason = !checked.length ? attr(form, 'data-reason-none') : checked.some(function (b) { return attr(b, 'data-state') !== 'active'; }) ? attr(form, 'data-reason-state') : '';
    $$('[data-bulk-action]', form).forEach(function (btn) { btn.disabled = !!reason; if (reason) btn.setAttribute('title', reason); else btn.removeAttribute('title'); });
  }

  on(document, 'click', function (e) {
    if (pal && !pal.classList.contains('hidden') && e.target === pal) closePalette();
    var t = closest(e.target, '[data-code-full],[data-open-palette],[data-drawer-toggle],[data-dialog-open],[data-dialog-close],[data-copy],[data-copy-from],[data-switch],[data-bulk-clear],[data-preset]');
    if (!t) return;
    if (t.hasAttribute('data-code-full')) { setCodeFull(!codeFull()); return; }
    if (has(t, 'data-open-palette')) return openPalette(attr(t, 'data-open-palette'));
    if (has(t, 'data-drawer-toggle')) return void document.body.classList.toggle('drawer-open');
    if (has(t, 'data-dialog-open')) { var d = document.getElementById(attr(t, 'data-dialog-open')); if (d && d.showModal) d.showModal(); return; }
    if (has(t, 'data-dialog-close')) { var dd = t.closest('dialog'); if (dd) dd.close(); return; }
    if (has(t, 'data-copy-from')) {
      var src = $(attr(t, 'data-copy-from'));
      if (src && navigator.clipboard) navigator.clipboard.writeText(Array.prototype.map.call(src.children, function (r) { return r.textContent; }).join('\n')).then(function () { say('Copied'); });
      return;
    }
    if (has(t, 'data-copy')) { if (navigator.clipboard) navigator.clipboard.writeText(attr(t, 'data-copy')).then(function () { say(attr($('#palette'), 'data-t-copied') || 'Copied'); }); return; }
    if (has(t, 'data-switch')) {
      var inp = document.getElementById(attr(t, 'data-switch')), v = attr(t, 'aria-checked') !== 'true';
      t.setAttribute('aria-checked', v ? 'true' : 'false'); if (inp) inp.value = v ? 'true' : 'false'; return;
    }
    if (has(t, 'data-bulk-clear')) {
      var f = bulkFormOf(t); if (!f) return;
      $$('input[name="server"][form="' + f.id + '"]').forEach(function (b) { b.checked = false; });
      refreshBulk(f);
      var allBox = $('input[data-bulk-all][form="' + f.id + '"]') || $('input[data-bulk-all]', f); if (allBox) allBox.focus();
      return;
    }
    if (has(t, 'data-preset') && t.form) attr(t, 'data-preset').split(',').forEach(function (pair) {
      var kv = pair.split('='), sel = $('select[name="level.' + kv[0] + '"]', t.form); if (sel) sel.value = kv[1];
    });
  });

  function slug(name) {
    var s = name.toLowerCase().replace(/[^a-z0-9]+/g, '-').replace(/^-+|-+$/g, '');
    return s.length > 63 ? s.slice(0, 63).replace(/-+$/, '') : s;
  }

  on(document, 'input', function (e) {
    var t = e.target;
    if (shouldMarkDirty(t)) dirty = true;
    if (t.id === 'pal-input') {
      if (palMode === 'all' && t.value.charAt(0) === ':') { palMode = 'act'; t.value = t.value.slice(1); $('#pal-prompt').textContent = ':'; }
      return refreshPalette();
    }
    if (has(t, 'data-confirm-name')) {
      var root = closest(t, 'dialog') || closest(t, 'form'), btn = root && $('[data-confirm-submit]', root);
      if (btn) btn.disabled = t.value !== attr(t, 'data-confirm-name');
    }
    if (t.id) $$('[data-slug-of="' + t.id + '"]').forEach(function (el) {
      var n = t.value.trim().toLowerCase(), keep = attr(el, 'data-slug-keep');
      var out = keep && new RegExp(keep).test(n) ? n : slug(n);
      out = out || attr(el, 'data-slug-empty') || '';
      if (el.tagName === 'INPUT') el.placeholder = out; else el.textContent = out;
    });
  });

  on(document, 'change', function (e) {
    var t = e.target; if (!t || !t.getAttribute) return;
    if (has(t, 'data-auto-submit') && t.form) return submitForm(t.form);
    if (shouldMarkDirty(t)) dirty = true;
    if (has(t, 'data-bulk-all')) {
      var f = bulkFormOf(t); if (f) { $$('input[name="server"][form="' + f.id + '"]').forEach(function (b) { b.checked = t.checked; }); refreshBulk(f); }
    } else if (t.name === 'server' && attr(t, 'form')) {
      var form = document.getElementById(attr(t, 'form')); if (form && has(form, 'data-bulk')) refreshBulk(form);
    } else if (t.matches && t.matches('input[data-pick]')) {
      var out = t.form && $('[data-pick-count]', t.form); if (out) out.textContent = String($$('input[data-pick]:checked', t.form).length);
    }
    syncDepends();
  });

  on(document, 'keydown', function (e) {
    var k = e.key;
    if (pal && !pal.classList.contains('hidden')) {
      if (k === 'Escape') { closePalette(); e.preventDefault(); }
      else if (k === 'ArrowDown' || ctrlStep(e) > 0) { palIdx = Math.min(palItems.length - 1, palIdx + 1); markPalette(); e.preventDefault(); }
      else if (k === 'ArrowUp' || ctrlStep(e) < 0) { palIdx = Math.max(0, palIdx - 1); markPalette(); e.preventDefault(); }
      else if (k === 'Enter') { if (palItems[palIdx]) runItem(palItems[palIdx]); e.preventDefault(); }
      else if (k === 'Backspace' && e.target.id === 'pal-input' && e.target.value === '' && palMode === 'act') { palMode = 'all'; $('#pal-prompt').textContent = '/'; refreshPalette(); e.preventDefault(); }
      return;
    }
    if (k === 'Escape') {
      if (closeKeys()) { e.preventDefault(); return; }
      var esc = $('[data-esc]'); if (esc && esc.offsetParent !== null && !typing(e.target)) { esc.click(); return e.preventDefault(); }
      if (document.body.classList.contains('drawer-open')) return void document.body.classList.remove('drawer-open');
      if (typing(e.target)) { e.target.blur(); setPending(false); return; }
      if (pendingG) return setPending(false);
      if (e.target.closest && e.target.closest('dialog')) return;
      if (currentRow()) { dropCursor(); return e.preventDefault(); }
      if (codeFull()) { setCodeFull(false); e.preventDefault(); return; }
      var cancel = cancelLink();
      if (cancel) {
        e.preventDefault();
        if (dirty && Date.now() - leaveAt > 2000) { leaveAt = Date.now(); return say(attr($('#keyline') || cancel, 'data-t-unsaved') || ''); }
        window.location.href = attr(cancel, 'href');
      }
      return;
    }
    if (k === 'Enter' && (e.metaKey || e.ctrlKey)) {
      var f = closest(e.target, 'form');
      if (f) {
        if (!($('[data-ed-stale]') && f.classList.contains('code-fill'))) f.requestSubmit();
        e.preventDefault();
      }
      return;
    }
    var step = ctrlStep(e);
    if (step) {
      if (typing(e.target) || (e.target.closest && e.target.closest('dialog')) || !rows().length) return;
      setPending(false); setCursor(step > 0 ? cursor + 1 : cursor < 0 ? 0 : cursor - 1); return e.preventDefault();
    }
    var half = ctrlHalf(e);
    if (half) {
      if (typing(e.target) || (e.target.closest && e.target.closest('dialog'))) return;
      setPending(false);
      var rs = rows();
      if (rs.length) setCursor(cursor + half * Math.max(1, Math.floor(window.innerHeight / 2 / Math.max(1, rs[0].offsetHeight))));
      else window.scrollBy(0, half * Math.round(window.innerHeight / 2));
      return e.preventDefault();
    }
    if (e.metaKey || e.ctrlKey || e.altKey) return;
    if (typing(e.target) || (e.target.closest && e.target.closest('dialog'))) return;
    if (pendingG) {
      setPending(false);
      if (k === 'g') { if (rows().length) setCursor(0); else window.scrollTo(0, 0); return e.preventDefault(); }
      var a = $('[data-go-key="' + escKey(k) + '"]'); if (a) { window.location.href = attr(a, 'href'); e.preventDefault(); }
      return;
    }
    switch (k) {
      case '/': return openPalette('all'), e.preventDefault();
      case ':': return openPalette('act'), e.preventDefault();
      case '?': return openKeys(), e.preventDefault();
      case 'g': return setPending(true), e.preventDefault();
      case 'j': case 'ArrowDown': if (rows().length) { setCursor(cursor + 1); e.preventDefault(); } return;
      case 'k': case 'ArrowUp': if (rows().length) { setCursor(cursor < 0 ? 0 : cursor - 1); e.preventDefault(); } return;
      case 'f': { var lg = $('#log'); if (lg) { setFollow(lg, !follow); say(attr(lg, follow ? 'data-t-follow-on' : 'data-t-follow-off')); e.preventDefault(); } return; }
      case 'G': { var l2 = $('#log'); if (rows().length) setCursor(rows().length - 1); else if (l2) setFollow(l2, true); else window.scrollTo(0, document.documentElement.scrollHeight); return e.preventDefault(); }
      case 'i': { var fi = firstField(); if (fi) { fi.focus(); e.preventDefault(); } return; }
      case 'Enter': { var r = currentRow(); if (r && attr(r, 'data-href')) { window.location.href = attr(r, 'data-href'); e.preventDefault(); } else if (r && has(r, 'data-enter')) { r.click(); e.preventDefault(); } return; }
      case '[': case ']': {
        var links = $$('.settings-nav a'), at = links.findIndex(function (l) { return attr(l, 'aria-current') === 'page'; }), n = links[at + (k === ']' ? 1 : -1)];
        if (at >= 0 && n) { window.location.href = attr(n, 'href'); e.preventDefault(); } return;
      }
    }
    if (k.length === 1) {
      var row = currentRow(), el = row && $('[data-key="' + escKey(k) + '"]', row);
      if (el && el.offsetParent !== null) { el.click(); return e.preventDefault(); }
      if (row && (k === 'x' || k === 'e')) {
        var to = attr(row, 'data-href') || attr(row, 'href');
        if (to && (attr(row, 'data-page-keys') || '').split(' ').indexOf(k) >= 0) { window.location.href = to + '#key-' + k; e.preventDefault(); }
        return;
      }
      if ((el = pageKey(k))) { el.click(); e.preventDefault(); }
    }
  });

  function logAtEnd(l) { return l.scrollHeight - l.scrollTop - l.clientHeight < 4; }
  function showFollow(v) { var c = $('[data-log-follow]'); if (c) c.checked = v; }
  function setFollow(l, v) { follow = v; showFollow(v); if (v) l.scrollTop = l.scrollHeight; }
  function logTools(l) { var b = $('[data-log-expand]'), sec = l.closest('.jobmain'); if (b) b.classList.toggle('hidden', !(sec && sec.classList.contains('log-full')) && l.scrollHeight <= l.clientHeight); }
  (function () {
    var log = $('#log'); if (!log) return;
    log.scrollTop = log.scrollHeight; logTools(log);
    log.addEventListener('scroll', function () { var end = logAtEnd(log); if (end !== follow) { follow = end; showFollow(end); } }, { passive: true });
    on(document, 'change', function (e) { if (e.target.matches && e.target.matches('[data-log-follow]')) setFollow(log, e.target.checked); });
    on(document, 'click', function (e) {
      var b = e.target.closest && e.target.closest('[data-log-expand]'), sec = log.closest('.jobmain');
      if (!b || !sec) return;
      var full = sec.classList.toggle('log-full');
      b.setAttribute('aria-pressed', full ? 'true' : 'false'); b.textContent = attr(b, full ? 'data-t-less' : 'data-t-more');
      if (follow) log.scrollTop = log.scrollHeight;
      if (full) sec.scrollIntoView({ block: 'start' });
      logTools(log);
    });
    on(window, 'resize', function () { logTools(log); });
    if (!has(log, 'data-stream') || !window.EventSource) return;
    var es = new EventSource(attr(log, 'data-stream')), fl = $('[data-log-follow]');
    if (fl) fl.closest('label').classList.remove('hidden');
    function swap(id, html) { var old = document.getElementById(id), t = mk('template'); if (!old) return; t.innerHTML = html; if (t.content.firstElementChild) old.replaceWith(t.content.firstElementChild); }
    on(es, 'line', function (e) { log.insertAdjacentHTML('beforeend', e.data); if (follow) log.scrollTop = log.scrollHeight; logTools(log); });
    on(es, 'steps', function (e) { swap('job-steps', e.data); });
    on(es, 'info', function (e) { var n = $('#job-log-info'); if (n) n.textContent = e.data; });
    on(es, 'state', function (e) { swap('job-head', e.data); });
    on(es, 'error', function () {
      // The timer may have disappeared before the stream connected.
      if (es.readyState !== EventSource.CLOSED || !$('#job-head')) return;
      fetch(window.location.pathname, { cache: 'no-store', redirect: 'manual' })
        .then(function (r) { if (r.status === 404) window.location.replace('/jobs'); })
        .catch(function () {});
    });
    on(es, 'done', function (e) {
      es.close();
      if (e.data === 'removed') { window.location.replace('/jobs'); return; }
      if (fl) fl.closest('label').classList.add('hidden');
      if (has(log, 'data-reload-on-done')) setTimeout(function () { window.location.reload(); }, 600);
    });
  })();

  (function () {
    var nav = $('.settings-nav');
    if (nav) {
      function ends() {
        var over = nav.scrollWidth - nav.clientWidth > 1;
        nav.classList.toggle('more-start', over && nav.scrollLeft > 1);
        nav.classList.toggle('more-end', over && nav.scrollLeft < nav.scrollWidth - nav.clientWidth - 1);
      }
      var cur = $('a[aria-current="page"]', nav);
      if (cur && nav.scrollWidth > nav.clientWidth) { var n = nav.getBoundingClientRect(), c = cur.getBoundingClientRect(); nav.scrollLeft += c.left - n.left - (n.width - c.width) / 2; }
      ends(); on(nav, 'scroll', ends, { passive: true }); on(window, 'resize', ends);
    }
    var groups = $$('details.rules');
    if (groups.length && window.matchMedia && window.matchMedia('(max-width: 760px)').matches) {
      var at = location.hash && document.getElementById(location.hash.slice(1));
      groups.forEach(function (g) { if (!at || !g.contains(at)) g.open = false; });
    }
  })();

  // Cancel only this request so htmx can poll again when the cell is visible.
  on(document, 'htmx:beforeRequest', function (e) {
    if (e.target.id === 'jobs-cell' && (document.hidden || e.target.offsetParent === null)) e.preventDefault();
  });
  on(document, 'htmx:responseError', function (e) {
    var x = e.detail && e.detail.xhr;
    if (x && x.status === 403) { var p = new DOMParser().parseFromString(x.responseText || '', 'text/html').querySelector('.forbidden'); if (p) say(p.textContent); }
  });
  on(document, 'htmx:afterSwap', function (e) {
    if (e.target.id === 'jobs-cell') return;
    cursor = -1;
    var c = $('[data-cursor]'), d = $('dialog[data-autoopen]');
    if (c) { var at = rows().indexOf(c); if (at >= 0) setCursor(at); }
    if (d) { d.removeAttribute('data-autoopen'); if (d.showModal && !d.open) d.showModal(); }
    if ($('[data-ed-stale]')) $$('[form="draft-form"][type="submit"],[data-code-save],[data-action="tpl.validate"]').forEach(function (el) { el.disabled = true; });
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

  var dragged = null, startOrder = '';
  function sortOrder(list) { return $$('[data-sort-id]', list).map(function (r) { return attr(r, 'data-sort-id'); }).join(','); }
  on(document, 'mousedown', function (e) {
    if (e.target.tagName === 'DIALOG' && e.target.open) {
      var r = e.target.getBoundingClientRect();
      if (e.clientX < r.left || e.clientX > r.right || e.clientY < r.top || e.clientY > r.bottom) e.target.close();
      return;
    }
    var h = closest(e.target, '[data-sort-handle]'), row = h && h.closest('[data-sort-id]');
    if (row) row.setAttribute('draggable', 'true');
  });
  on(document, 'dragstart', function (e) {
    var r = closest(e.target, '[data-sortable] [data-sort-id][draggable]'); if (!r) return;
    dragged = r; startOrder = sortOrder(r.closest('[data-sortable]')); r.classList.add('dragging');
    if (e.dataTransfer) { e.dataTransfer.effectAllowed = 'move'; e.dataTransfer.setData('text/plain', attr(r, 'data-sort-id')); }
  });
  on(document, 'dragover', function (e) {
    var over = dragged && closest(e.target, '[data-sort-id]');
    if (!over || over === dragged || over.parentNode !== dragged.parentNode) return;
    e.preventDefault();
    var b = over.getBoundingClientRect();
    over.parentNode.insertBefore(dragged, e.clientY > b.top + b.height / 2 ? over.nextSibling : over);
  });
  function dropped() {
    if (!dragged) return;
    var r = dragged, list = r.closest('[data-sortable]'); dragged = null;
    r.classList.remove('dragging'); r.removeAttribute('draggable');
    var order = list && sortOrder(list), form = list && ($('form[data-sortable-form]', list.parentNode) || $('form[data-sortable-form]'));
    if (order && order !== startOrder && form) { $('input[name="order"]', form).value = order; submitForm(form); }
  }
  on(document, 'drop', function (e) { if (dragged) { e.preventDefault(); dropped(); } });
  on(document, 'dragend', dropped);

  function syncDepends() {
    $$('[data-depends]').forEach(function (el) {
      var want = attr(el, 'data-when'), all = $$('[name="' + attr(el, 'data-depends') + '"]', el.closest('form') || document);
      var v = !all.length || all.some(function (i) { return i.tagName === 'SELECT' ? i.value === want : i.checked && i.value === want; });
      el.classList.toggle('hidden', !v);
      $$('input, select, textarea', el).forEach(function (f) { f.disabled = !v; });
    });
  }
  function clearEntry(entry) {
    $$('input', entry).forEach(function (i) { i.value = ''; i.removeAttribute('aria-invalid'); });
    $$('.err', entry).forEach(function (el) { el.remove(); });
  }
  var addrRows = $('#addr-rows');
  if (addrRows) {
    var addAddr = $('[data-addr-add]');
    if (addAddr) on(addAddr, 'click', function () {
      var entries = $$('[data-addr-entry]', addrRows), entry = entries.length && entries[entries.length - 1].cloneNode(true);
      if (!entry) return;
      clearEntry(entry); addrRows.appendChild(entry);
      var first = $('input', entry); if (first) first.focus();
    });
    on(addrRows, 'click', function (e) {
      var entry = closest(closest(e.target, '[data-addr-remove]'), '[data-addr-entry]');
      if (!entry) return;
      if ($$('[data-addr-entry]', addrRows).length === 1) { clearEntry(entry); var first = $('input', entry); if (first) first.focus(); }
      else entry.remove();
    });
  }

  on(document, 'DOMContentLoaded', function () {
    var m = /^#key-([a-z])$/.exec(window.location.hash), el = m && pageKey(m[1]), f = $('form[data-bulk]');
    if (m) { history.replaceState(null, '', window.location.pathname + window.location.search); if (el) el.click(); }
    if (f) refreshBulk(f);
    syncDepends();
  });
})();
