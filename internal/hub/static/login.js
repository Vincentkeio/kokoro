(function () {
  'use strict';
  var input = document.getElementById('login-password');
  var toggle = document.querySelector('[data-reveal-password]');
  if (!input || !toggle) return;
  function reveal(visible) {
    input.type = visible ? 'text' : 'password';
    toggle.textContent = visible ? '隐藏' : '显示';
    toggle.setAttribute('aria-label', visible ? '隐藏密码' : '显示密码');
  }
  reveal(false);
  toggle.hidden = false;
  toggle.addEventListener('click', function () { reveal(input.type === 'password'); });
  input.form.addEventListener('submit', function () { reveal(false); });
  window.addEventListener('pagehide', function () { reveal(false); });
})();
