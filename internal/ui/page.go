package ui

// pageHTML is the whole UI: one file, no build step, no CDN. hpscan ships as
// a single binary with no external dependencies and this keeps it that way.
//
// The page is deliberately plain. It is used standing at a flatbed, often on
// a phone, so the controls are large, the state is always visible, and the
// primary action never moves.
const pageHTML = `<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>hpscan</title>
<style>
  :root {
    --bg: #f6f6f4; --fg: #1a1a1a; --muted: #6b6b6b;
    --card: #fff; --line: #ddd; --accent: #16601f; --danger: #8a1c1c;
  }
  @media (prefers-color-scheme: dark) {
    :root { --bg:#17181a; --fg:#eaeaea; --muted:#9a9a9a; --card:#212225; --line:#34363a; --accent:#4caf50; --danger:#e06c6c; }
  }
  * { box-sizing: border-box; }
  body { margin:0; padding:16px; background:var(--bg); color:var(--fg);
         font:15px/1.5 system-ui, -apple-system, Segoe UI, Roboto, sans-serif; }
  .wrap { max-width: 720px; margin: 0 auto; }
  h1 { font-size:1.15rem; margin:0 0 2px; }
  .sub { color:var(--muted); font-size:.85rem; margin-bottom:16px; word-break:break-all; }
  .card { background:var(--card); border:1px solid var(--line); border-radius:10px;
          padding:16px; margin-bottom:14px; }
  button { font:inherit; font-weight:600; border-radius:8px; border:1px solid var(--line);
           padding:14px 18px; background:var(--card); color:var(--fg); cursor:pointer; }
  button:disabled { opacity:.45; cursor:not-allowed; }
  .primary { background:var(--accent); border-color:var(--accent); color:#fff;
             width:100%; padding:20px; font-size:1.05rem; }
  .row { display:flex; gap:10px; flex-wrap:wrap; }
  .row button { flex:1 1 auto; }
  .count { font-size:2rem; font-weight:700; }
  .count span { font-size:.9rem; font-weight:400; color:var(--muted); }
  .thumbs { display:flex; gap:10px; overflow-x:auto; padding-top:4px; }
  .thumbs figure { margin:0; flex:0 0 auto; text-align:center; }
  .thumbs img { height:130px; border:1px solid var(--line); border-radius:4px;
                background:#fff; display:block; }
  .thumbs figcaption { font-size:.75rem; color:var(--muted); }
  .msg { padding:11px 13px; border-radius:8px; margin-bottom:14px; display:none; font-size:.9rem; }
  .msg.ok { display:block; background:#e6f4ea; color:#14521f; }
  .msg.err { display:block; background:#fbe9e9; color:var(--danger); }
  @media (prefers-color-scheme: dark) {
    .msg.ok { background:#17331d; color:#8fd39b; } .msg.err { background:#3a1d1d; color:#f0a0a0; }
  }
  .hint { color:var(--muted); font-size:.82rem; margin-top:10px; }
</style>
</head>
<body>
<div class="wrap">
  <h1>hpscan</h1>
  <div class="sub" id="sub">&nbsp;</div>

  <div class="msg" id="msg"></div>

  <div class="card">
    <button class="primary" id="scan">Scan a page</button>
    <div class="hint" id="hint">Put the page on the glass, then press Scan.</div>
  </div>

  <div class="card">
    <div class="count"><span id="n">0</span> <span>page(s) in this document</span></div>
    <div class="thumbs" id="thumbs"></div>
    <div class="row" style="margin-top:14px">
      <button id="save" disabled>Save as PDF</button>
      <button id="savejpg" disabled>Save as JPEG</button>
      <button id="undo" disabled>Remove last</button>
      <button id="reset" disabled>Discard</button>
    </div>
  </div>
</div>
<script>
var busy = false;

function show(kind, text) {
  var m = document.getElementById('msg');
  m.className = 'msg ' + kind;
  m.textContent = text;
}
function clearMsg() { document.getElementById('msg').className = 'msg'; }

function render(st) {
  document.getElementById('n').textContent = st.pages;
  var has = st.pages > 0;
  ['save','savejpg','undo','reset'].forEach(function (id) {
    document.getElementById(id).disabled = !has || busy;
  });
  document.getElementById('scan').disabled = busy;
  document.getElementById('scan').textContent = busy ? 'Scanning...' : (has ? 'Scan another page' : 'Scan a page');
  document.getElementById('sub').textContent =
    st.printer + '  ·  ' + st.dpi + ' dpi ' + (st.color ? 'colour' : 'grey') + '  ·  ' + st.output_dir;

  var t = document.getElementById('thumbs');
  t.innerHTML = '';
  for (var i = 1; i <= st.pages; i++) {
    var f = document.createElement('figure');
    var img = document.createElement('img');
    // cache-bust: page N changes when a page is removed and rescanned
    img.src = '/api/page/' + i + '?v=' + Date.now();
    var c = document.createElement('figcaption');
    c.textContent = i;
    f.appendChild(img); f.appendChild(c); t.appendChild(f);
  }
}

function call(path, opts) {
  opts = opts || {};
  // The server refuses mutating requests without this header. A cross-origin
  // form cannot set one, which is what makes it a CSRF guard.
  opts.headers = Object.assign({}, opts.headers, { 'X-Hpscan': '1' });
  return fetch(path, opts).then(function (r) {
    return r.json().then(function (j) {
      if (!r.ok) { throw new Error(j.error || ('HTTP ' + r.status)); }
      return j;
    });
  });
}

function refresh() { return call('/api/state').then(render); }

document.getElementById('scan').onclick = function () {
  clearMsg();
  busy = true;
  refresh();
  call('/api/scan', { method: 'POST' })
    .then(function (st) { busy = false; render(st); show('ok', 'Page ' + st.pages + ' scanned.'); })
    .catch(function (e) { busy = false; refresh(); show('err', e.message); });
};

function save(fmt) {
  clearMsg();
  busy = true; refresh();
  call('/api/save?format=' + fmt, { method: 'POST' })
    .then(function (r) {
      busy = false; render(r.state);
      show('ok', 'Saved ' + r.saved.join(', '));
    })
    .catch(function (e) { busy = false; refresh(); show('err', e.message); });
}
document.getElementById('save').onclick = function () { save('pdf'); };
document.getElementById('savejpg').onclick = function () { save('jpeg'); };

document.getElementById('undo').onclick = function () {
  clearMsg();
  call('/api/undo', { method: 'POST' }).then(render).catch(function (e) { show('err', e.message); });
};
document.getElementById('reset').onclick = function () {
  if (!confirm('Discard the scanned pages?')) { return; }
  clearMsg();
  call('/api/reset', { method: 'POST' }).then(render).catch(function (e) { show('err', e.message); });
};

refresh();
</script>
</body>
</html>
`
