// Turns every select[data-combobox] into one text box with a filterable dropdown.
// The original select stays in the DOM (hidden) so form submission and htmx keep working.
(function () {
  var nextId = 0;

  function enhance(select) {
    if (select.dataset.enhanced) return;
    select.dataset.enhanced = '1';

    var required = select.required;
    select.required = false;

    var wrap = document.createElement('div');
    wrap.className = 'combo';
    var input = document.createElement('input');
    input.type = 'text';
    input.className = 'combo-input';
    input.required = required;
    input.autocomplete = 'off';
    input.setAttribute('role', 'combobox');
    input.setAttribute('aria-autocomplete', 'list');
    input.setAttribute('aria-expanded', 'false');
    var list = document.createElement('ul');
    list.className = 'combo-list';
    list.id = 'combo-list-' + nextId++;
    list.setAttribute('role', 'listbox');
    list.hidden = true;
    input.setAttribute('aria-controls', list.id);
    wrap.appendChild(input);
    wrap.appendChild(list);
    select.parentNode.insertBefore(wrap, select);

    var shown = [];
    var active = -1;

    function choices() {
      return Array.prototype.filter.call(select.options, function (o) {
        return !o.disabled && o.value !== '';
      });
    }

    function selected() {
      var o = select.selectedOptions[0];
      return o && !o.disabled && o.value !== '' ? o : null;
    }

    function validate() {
      var o = selected();
      var ok = o ? input.value === o.text : input.value === '' && !required;
      input.setCustomValidity(ok ? '' : 'Choose an option from the list');
    }

    function syncText() {
      var o = selected();
      input.value = o ? o.text : '';
      var placeholder = Array.prototype.find.call(select.options, function (opt) {
        return opt.disabled || opt.value === '';
      });
      input.placeholder = placeholder ? placeholder.text : 'Select';
      validate();
    }

    function setActive(i) {
      active = i;
      Array.prototype.forEach.call(list.children, function (li, idx) {
        li.classList.toggle('active', idx === i);
      });
      if (i >= 0 && list.children[i]) {
        input.setAttribute('aria-activedescendant', list.children[i].id);
        list.children[i].scrollIntoView({ block: 'nearest' });
      } else {
        input.removeAttribute('aria-activedescendant');
      }
    }

    function render(filter) {
      var q = filter.trim().toLowerCase();
      shown = choices().filter(function (o) {
        return q === '' || o.text.toLowerCase().indexOf(q) !== -1;
      });
      list.textContent = '';
      shown.forEach(function (o, i) {
        var li = document.createElement('li');
        li.id = list.id + '-' + i;
        li.setAttribute('role', 'option');
        li.setAttribute('aria-selected', o.selected ? 'true' : 'false');
        li.textContent = o.text;
        li.addEventListener('mousedown', function (e) {
          e.preventDefault();
          choose(o);
        });
        list.appendChild(li);
      });
      if (shown.length === 0) {
        var empty = document.createElement('li');
        empty.className = 'empty';
        empty.textContent = 'No matches';
        list.appendChild(empty);
      }
      var cur = shown.findIndex(function (o) { return o.selected; });
      setActive(q === '' ? cur : (shown.length ? 0 : -1));
    }

    function open(filter) {
      render(filter);
      list.hidden = false;
      input.setAttribute('aria-expanded', 'true');
    }

    function close() {
      list.hidden = true;
      input.setAttribute('aria-expanded', 'false');
      setActive(-1);
    }

    function choose(option) {
      select.value = option.value;
      syncText();
      close();
      select.dispatchEvent(new Event('change', { bubbles: true }));
    }

    input.addEventListener('focus', function () {
      input.select();
      open('');
    });
    input.addEventListener('click', function () {
      if (list.hidden) open('');
    });
    input.addEventListener('input', function () {
      open(input.value);
      validate();
    });
    input.addEventListener('blur', function () {
      close();
      syncText();
    });
    list.addEventListener('mousedown', function (e) { e.preventDefault(); });
    input.addEventListener('keydown', function (e) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        e.preventDefault();
        if (list.hidden) {
          open('');
          return;
        }
        if (shown.length === 0) return;
        var step = e.key === 'ArrowDown' ? 1 : -1;
        setActive((active + step + shown.length) % shown.length);
      } else if (e.key === 'Enter') {
        if (!list.hidden) {
          e.preventDefault();
          if (active >= 0 && shown[active]) choose(shown[active]);
        }
      } else if (e.key === 'Escape') {
        if (!list.hidden) {
          e.preventDefault();
          close();
          syncText();
        }
      }
    });

    select._comboRebuild = function () {
      close();
      syncText();
    };
    syncText();
  }

  function enhanceAll(root) {
    if (root.matches && root.matches('select[data-combobox]')) enhance(root);
    if (root.querySelectorAll) root.querySelectorAll('select[data-combobox]').forEach(enhance);
  }

  enhanceAll(document);
  document.addEventListener('DOMContentLoaded', function () { enhanceAll(document); });
  document.addEventListener('htmx:afterSwap', function (e) {
    var target = e.detail.target;
    if (target._comboRebuild) target._comboRebuild();
    enhanceAll(target.parentNode || document);
  });
})();
