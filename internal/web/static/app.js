(function () {
  var root = document.documentElement;
  var autoRefreshTimer = null;

  function initAutoRefresh() {
    if (autoRefreshTimer) {
      clearTimeout(autoRefreshTimer);
      autoRefreshTimer = null;
    }
    var target = document.querySelector('[data-auto-refresh]');
    if (!target) return;
    var ms = parseInt(target.getAttribute('data-auto-refresh'), 10);
    if (!isFinite(ms) || ms < 250) return;
    autoRefreshTimer = setTimeout(function () {
      window.location.reload();
    }, ms);
  }

  function initModelSource() {
    document.querySelectorAll('[data-model-feature]').forEach(function (feature) {
      var source = feature.querySelector('[data-model-source]');
      var fallback = feature.querySelector('[data-model-fallback]');
      var shared = feature.querySelector('[data-model-shared]');
      var local = feature.querySelector('[data-model-local]');
      if (!source) return;
      var readOnly = feature.dataset.modelReadonly === 'true';
      function setDisabled(section, disabled) {
        if (!section || readOnly) return;
        section.querySelectorAll('input, select, textarea').forEach(function (el) {
          el.disabled = disabled;
        });
      }
      function sync() {
        var sharedOn = source.value === 'shared';
        if (shared) shared.hidden = !sharedOn;
        setDisabled(shared, !sharedOn);
        var fallbackLocal = fallback && fallback.value === 'local';
        var localOn = !sharedOn || fallbackLocal;
        if (local) local.hidden = !localOn;
        setDisabled(local, !localOn);
      }
      if (!source.dataset.modelBound) {
        source.dataset.modelBound = '1';
        source.addEventListener('change', sync);
      }
      if (fallback && !fallback.dataset.modelBound) {
        fallback.dataset.modelBound = '1';
        fallback.addEventListener('change', sync);
      }
      sync();
    });
  }

  function initTheme() {
    var btn = document.getElementById('theme-toggle');
    if (!btn || btn.dataset.bound) return;
    btn.dataset.bound = '1';
    var label = function () {
      btn.title = root.dataset.theme === 'dark' ? 'Switch to light' : 'Switch to dark';
    };
    btn.addEventListener('click', function () {
      var next = root.dataset.theme === 'dark' ? 'light' : 'dark';
      root.dataset.theme = next;
      try { localStorage.setItem('diy-theme', next); } catch (e) {}
      label();
    });
    label();
  }

  function initAccent() {
    var dots = document.querySelectorAll('.accent-dot');
    if (!dots.length) return;
    var colors = ['indigo', 'turquoise', 'green', 'yellow', 'pink'];

    function apply(name) {
      if (colors.indexOf(name) < 0) name = 'indigo';
      root.dataset.accent = name;
      dots.forEach(function (dot) {
        dot.setAttribute('aria-pressed', dot.dataset.accent === name ? 'true' : 'false');
      });
      try { localStorage.setItem('diy-accent', name); } catch (e) {}
    }

    dots.forEach(function (dot) {
      if (dot.dataset.bound) return;
      dot.dataset.bound = '1';
      dot.addEventListener('click', function () { apply(dot.dataset.accent); });
    });
    apply(root.dataset.accent || 'indigo');
  }

  function initConfirm() {
    document.querySelectorAll('[data-confirm-source], [data-confirm-name]').forEach(function (input) {
      if (input.dataset.bound) return;
      input.dataset.bound = '1';
      var form = input.form;
      if (!form) return;
      var submit = form.querySelector('button[type="submit"]');
      if (!submit) return;

      if (input.hasAttribute('data-confirm-name')) {
        var expected = input.getAttribute('data-confirm-name');
        var syncFixed = function () {
          submit.disabled = input.value.trim() !== expected;
        };
        input.addEventListener('input', syncFixed);
        syncFixed();
        return;
      }

      var source = form.querySelector('[name="' + input.getAttribute('data-confirm-source') + '"]');
      if (!source) return;
      var sync = function () {
        var opt = source.options[source.selectedIndex];
        var name = opt ? opt.getAttribute('data-name') : '';
        submit.disabled = !name || input.value.trim() !== name;
      };
      source.addEventListener('change', sync);
      input.addEventListener('input', sync);
      sync();
    });
  }

  // execCommand is the only option outside a secure context. The admin UI is
  // often opened over plain HTTP on a LAN address, where navigator.clipboard is
  // undefined, so the button must not depend on it.
  function legacyCopy(value) {
    var ta = document.createElement('textarea');
    ta.value = value;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.top = '-1000px';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    ta.setSelectionRange(0, value.length);
    var ok = false;
    try { ok = document.execCommand('copy'); } catch (e) { ok = false; }
    document.body.removeChild(ta);
    return ok;
  }

  function copyText(value) {
    if (window.isSecureContext && navigator.clipboard && navigator.clipboard.writeText) {
      return navigator.clipboard.writeText(value).catch(function () {
        if (legacyCopy(value)) return;
        throw new Error('copy failed');
      });
    }
    if (legacyCopy(value)) return Promise.resolve();
    return Promise.reject(new Error('copy failed'));
  }

  function selectCopySource(el) {
    var code = el.closest('.copy-row') && el.closest('.copy-row').querySelector('code');
    if (!code) return;
    var range = document.createRange();
    range.selectNodeContents(code);
    var sel = window.getSelection();
    sel.removeAllRanges();
    sel.addRange(range);
  }

  function copyFeedback(el, ok) {
    if (!el.dataset.label) el.dataset.label = el.textContent;
    el.textContent = ok ? 'Copied' : 'Press Ctrl+C';
    el.classList.toggle('copied', ok);
    el.classList.toggle('copy-failed', !ok);
    if (!ok) selectCopySource(el);
    clearTimeout(el.copyTimer);
    el.copyTimer = setTimeout(function () {
      el.textContent = el.dataset.label;
      el.classList.remove('copied', 'copy-failed');
    }, 1800);
  }

  function initCopy() {
    document.querySelectorAll('[data-copy]').forEach(function (el) {
      if (el.dataset.bound) return;
      el.dataset.bound = '1';
      el.addEventListener('click', function () {
        copyText(el.getAttribute('data-copy') || '').then(function () {
          copyFeedback(el, true);
        }, function () {
          copyFeedback(el, false);
        });
      });
    });
  }

  function initKeyActions() {
    if (!window.fetch || !window.DOMParser) return;
    document.querySelectorAll('form.key-action-form').forEach(function (form) {
      if (form.dataset.bound) return;
      form.dataset.bound = '1';
      form.addEventListener('submit', async function (event) {
        event.preventDefault();
        var button = form.querySelector('button[type="submit"]');
        if (button) button.disabled = true;
        try {
          var resp = await fetch(form.action, {
            method: form.method || 'POST',
            body: new FormData(form),
            credentials: 'same-origin',
            headers: { Accept: 'text/html' }
          });
          if (!resp.ok) throw new Error('HTTP ' + resp.status);
          var doc = new DOMParser().parseFromString(await resp.text(), 'text/html');
          var fresh = doc.querySelector('#access-keys');
          var current = document.querySelector('#access-keys');
          if (!fresh || !current) throw new Error('key panel missing');
          current.replaceWith(fresh);
          initKeyActions();
        } catch (e) {
          if (button) button.disabled = false;
          form.submit();
        }
      });
    });
  }

  function initDeleteDialog() {
    var dialog = document.getElementById('delete-deployment-dialog');
    var open = document.querySelector('[data-open-delete]');
    if (!dialog || !open) return;
    var input = document.getElementById('delete-confirm');
    var submit = document.getElementById('delete-deployment-submit');
    var close = dialog.querySelector('[data-close-delete]');
    var reset = function () {
      if (input) input.value = '';
      if (submit) submit.disabled = true;
    };
    if (!open.dataset.bound) {
      open.dataset.bound = '1';
      open.addEventListener('click', function () {
        reset();
        if (dialog.showModal) dialog.showModal(); else dialog.setAttribute('open', '');
        if (input) input.focus();
      });
    }
    if (close && !close.dataset.bound) {
      close.dataset.bound = '1';
      close.addEventListener('click', function () { dialog.close(); });
    }
    if (input && !input.dataset.bound) {
      input.dataset.bound = '1';
      input.addEventListener('input', function () {
        if (submit) submit.disabled = input.value.trim() !== 'Delete';
      });
    }
  }

  function initUserDialog() {
    var dialog = document.getElementById('new-user-dialog');
    if (!dialog) return;
    var openers = document.querySelectorAll('[data-open-user-dialog]');
    Array.prototype.forEach.call(openers, function (button) {
      if (button.dataset.bound) return;
      button.dataset.bound = '1';
      button.addEventListener('click', function () {
        if (dialog.showModal) dialog.showModal(); else dialog.setAttribute('open', '');
      });
    });
    var closers = dialog.querySelectorAll('[data-close-user-dialog]');
    Array.prototype.forEach.call(closers, function (button) {
      if (button.dataset.bound) return;
      button.dataset.bound = '1';
      button.addEventListener('click', function () {
        if (dialog.close) dialog.close(); else dialog.removeAttribute('open');
      });
    });
    if (!dialog.dataset.bound) {
      dialog.dataset.bound = '1';
      dialog.addEventListener('click', function (event) {
        if (event.target !== dialog) return;
        if (dialog.close) dialog.close(); else dialog.removeAttribute('open');
      });
    }
    if (dialog.hasAttribute('data-auto-open') && !dialog.open) {
      if (dialog.showModal) dialog.showModal(); else dialog.setAttribute('open', '');
    }
  }

  function initConfirmForms() {
    if (document.documentElement.dataset.confirmFormsBound) return;
    document.documentElement.dataset.confirmFormsBound = '1';
    document.addEventListener('submit', function (event) {
      var form = event.target.closest('form[data-confirm]');
      if (!form) return;
      if (window.confirm(form.getAttribute('data-confirm'))) return;
      event.preventDefault();
      event.stopImmediatePropagation();
    }, true);
  }

  function initExposureToggle() {
    var all = document.getElementById('exposure-all');
    var detail = document.getElementById('exposure-detail');
    if (!all || !detail) return;
    function sync() { detail.hidden = all.checked; }
    if (!all.dataset.bound) {
      all.dataset.bound = '1';
      all.addEventListener('change', sync);
    }
    sync();
  }

  function initMenu() {
    var app = document.querySelector('.app');
    var toggle = document.querySelector('[data-menu-toggle]');
    if (!app || !toggle) return;
    function setMenu(open) {
      app.classList.toggle('menu-open', open);
      toggle.setAttribute('aria-expanded', open ? 'true' : 'false');
    }
    if (!toggle.dataset.menuBound) {
      toggle.dataset.menuBound = '1';
      toggle.addEventListener('click', function () {
        setMenu(!app.classList.contains('menu-open'));
      });
    }
    if (!app.dataset.menuCloseBound) {
      app.dataset.menuCloseBound = '1';
      app.addEventListener('click', function (event) {
        if (event.target.closest('[data-menu-close], .sidebar .nav a')) setMenu(false);
      });
    }
    if (!document.documentElement.dataset.menuEscBound) {
      document.documentElement.dataset.menuEscBound = '1';
      document.addEventListener('keydown', function (event) {
        if (event.key !== 'Escape') return;
        var current = document.querySelector('.app');
        if (!current) return;
        current.classList.remove('menu-open');
        var button = current.querySelector('[data-menu-toggle]');
        if (button) button.setAttribute('aria-expanded', 'false');
      });
    }
  }

  function initPage() {
    initAutoRefresh();
    initModelSource();
    initTheme();
    initAccent();
    initConfirm();
    initCopy();
    initKeyActions();
    initDeleteDialog();
    initUserDialog();
    initMenu();
    initConfirmForms();
    initExposureToggle();
  }

  async function navigate(url, push) {
    try {
      var resp = await fetch(url, {
        credentials: 'same-origin',
        headers: { Accept: 'text/html' }
      });
      if (!resp.ok) throw new Error('HTTP ' + resp.status);
      var html = await resp.text();
      var doc = new DOMParser().parseFromString(html, 'text/html');
      var app = doc.querySelector('.app');
      if (!app) throw new Error('no app shell');
      document.querySelector('.app').replaceWith(app);
      document.title = doc.title;
      if (push) history.pushState({ url: url }, '', url);
      initPage();
      window.scrollTo(0, 0);
    } catch (e) {
      window.location.href = url;
    }
  }

  document.addEventListener('click', function (event) {
    if (event.defaultPrevented || event.button !== 0) return;
    if (event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    var link = event.target.closest('a[data-nav]');
    if (!link || link.target) return;
    var href = link.getAttribute('href');
    if (!href || href.charAt(0) === '#') return;
    var url = new URL(href, window.location.href);
    if (url.origin !== window.location.origin) return;
    event.preventDefault();
    navigate(url.href, true);
  });

  window.addEventListener('popstate', function () {
    navigate(window.location.href, false);
  });

  initPage();
})();
