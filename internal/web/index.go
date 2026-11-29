package web

// indexHTML is the whole browser client: no framework, no build step, no
// external requests. It is served from the binary and stays small enough to read
// in one sitting, which is the point of ADR-006.
//
// The flow is three states: waiting for a token, uploading, done. Chunks go up
// with fetch and a Blob slice; on failure the client asks for the status bitmap
// and resumes from the first missing chunk rather than restarting.
const indexHTML = `<!doctype html>
<html lang="zh">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1,viewport-fit=cover">
<title>Ferry</title>
<style>
:root{--bg:#0e1116;--card:#171c24;--fg:#e6edf3;--muted:#8b949e;--pri:#3b82f6;--ok:#22c55e;--err:#ef4444}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;background:var(--bg);color:var(--fg);
  font:16px/1.5 -apple-system,BlinkMacSystemFont,"Segoe UI",system-ui,sans-serif;
  display:flex;align-items:center;justify-content:center;padding:24px}
main{width:100%;max-width:520px}
h1{margin:0 0 4px;font-size:22px;font-weight:600;letter-spacing:.3px}
p.sub{margin:0 0 24px;color:var(--muted);font-size:14px}
.card{background:var(--card);border:1px solid #232a35;border-radius:14px;padding:20px;margin-bottom:14px}
.row{display:flex;justify-content:space-between;align-items:baseline;gap:12px;margin-bottom:10px}
.name{font-weight:600;word-break:break-all}
.size{color:var(--muted);font-size:13px;white-space:nowrap}
.bar{height:8px;background:#0b0e13;border-radius:99px;overflow:hidden;margin:8px 0 6px}
.bar>i{display:block;height:100%;width:0;background:var(--pri);transition:width .2s}
.stat{font-size:13px;color:var(--muted);font-variant-numeric:tabular-nums}
button{width:100%;padding:16px;border:0;border-radius:12px;background:var(--pri);color:#fff;
  font-size:17px;font-weight:600;cursor:pointer;-webkit-tap-highlight-color:transparent}
button:disabled{opacity:.45;cursor:default}
button.ghost{background:transparent;border:1px solid #2b333f;color:var(--fg);font-weight:500;padding:12px}
.hint{font-size:13px;color:var(--muted);margin-top:14px;line-height:1.6}
.err{color:var(--err);font-size:14px;margin-top:12px;word-break:break-word}
.ok{color:var(--ok)}
code{background:#0b0e13;padding:2px 6px;border-radius:5px;font-size:13px;word-break:break-all}
</style>
</head>
<body>
<main>
  <h1 id="title">Ferry</h1>
  <p class="sub" id="sub">正在连接…</p>

  <div id="files"></div>

  <div class="card" id="actions" hidden>
    <button id="go">开始接收</button>
    <div class="hint" id="note"></div>
  </div>

  <div class="err" id="err" hidden></div>
</main>
<script>
(function(){
  // The token arrives either as ?t=... or in the path (/j/<token>). The QR code
  // uses the path form because it is shorter.
  var token = new URLSearchParams(location.search).get('t') || '';
  if(!token && location.pathname.indexOf('/j/')===0){ token=location.pathname.slice(3).split('/')[0]; }
  var sid = '', chunkSize = 1<<20, files = [], part = {};
  var elTitle=document.getElementById('title'), elSub=document.getElementById('sub'),
      elFiles=document.getElementById('files'), elGo=document.getElementById('go'),
      elErr=document.getElementById('err'), elActions=document.getElementById('actions'),
      elNote=document.getElementById('note');

  function fail(msg){ elErr.hidden=false; elErr.textContent=msg; }
  function human(n){ if(n<1024)return n+' B'; var u=['KiB','MiB','GiB','TiB'],i=-1;
    do{n/=1024;i++}while(n>=1024&&i<u.length-1); return n.toFixed(1)+' '+u[i]; }

  function render(){
    elFiles.innerHTML='';
    files.forEach(function(f){
      var d=document.createElement('div'); d.className='card';
      d.innerHTML='<div class="row"><span class="name"></span><span class="size"></span></div>'+
        '<div class="bar"><i></i></div><div class="stat">等待</div>';
      d.querySelector('.name').textContent=f.name;
      d.querySelector('.size').textContent=human(f.size);
      elFiles.appendChild(d);
      f.el=d;
      f.bar=d.querySelector('.bar>i');
      f.stat=d.querySelector('.stat');
    });
  }

  function setStat(f,done,total,text){
    var pct = total? Math.min(100,done/total*100):0;
    f.bar.style.width=pct.toFixed(1)+'%';
    f.stat.textContent=text||(human(done)+' / '+human(total)+'  '+pct.toFixed(0)+'%');
  }

  // Handshake: exchange the QR token for a session.
  fetch('/api/v1/session',{method:'POST',headers:{'Content-Type':'application/json'},
    body:JSON.stringify({token:token,device:navigator.userAgent.slice(0,80)})})
  .then(function(r){ return r.json().then(function(j){ return {ok:r.ok,j:j}; }); })
  .then(function(res){
    if(!res.ok){ throw new Error(res.j.error||'会话建立失败'); }
    sid=res.j.session_id; chunkSize=res.j.chunk_size||chunkSize; files=res.j.files||[];
    elTitle.textContent='接收文件';
    elSub.textContent=files.length+' 个文件 · 每块 '+human(chunkSize);
    render(); elActions.hidden=false;
  })
  .catch(function(e){ elSub.textContent='无法开始'; fail(e.message); });

  // Upload one file, resuming from the server's bitmap on failure.
  function uploadFile(f){
    return new Promise(function(resolve,reject){
      var startChunk=0;
      function fetchStatusThenUpload(){
        fetch('/api/v1/session/'+sid+'/status').then(function(r){return r.json()}).then(function(j){
          var mine=(j.files||[]).filter(function(x){return x.id===f.id})[0];
          startChunk = mine? (mine.next||0):0;
          pump();
        }).catch(function(){ pump(); });
      }
      function pump(){
        var idx=startChunk, sent=idx*chunkSize;
        function next(){
          if(idx*chunkSize>=f.size){ finish(); return; }
          var from=idx*chunkSize, to=Math.min(from+chunkSize,f.size);
          var blob=f.file.slice(from,to);
          fetch('/api/v1/session/'+sid+'/file/'+f.id+'/chunk/'+idx,{method:'PUT',body:blob})
          .then(function(r){
            if(r.status===409){
              // Someone else advanced the cursor, or our index was stale: resync.
              return r.json().then(function(j){ idx=j.expected; sent=idx*chunkSize; next(); });
            }
            if(!r.ok){ throw new Error('chunk '+idx+' failed ('+r.status+')'); }
            idx++; sent=to;
            setStat(f,sent,f.size);
            next();
          })
          .catch(function(e){
            // One retry after a resync, then give up with a clear message rather
            // than looping forever on a dead connection.
            if(!f._retried){ f._retried=true; fetchStatusThenUpload(); }
            else { reject(e); }
          });
        }
        next();
      }
      function finish(){ setStat(f,f.size,f.size,'校验中…'); resolve(); }
      fetchStatusThenUpload();
    });
  }

  elGo.addEventListener('click',function(){
    elGo.disabled=true; elErr.hidden=true; elNote.textContent='请勿关闭此页面。';
    var chain=Promise.resolve();
    files.forEach(function(f){ chain=chain.then(function(){ return uploadFile(f); }); });
    chain.then(function(){
      return fetch('/api/v1/session/'+sid+'/complete',{method:'POST'}).then(function(r){return r.json()});
    }).then(function(j){
      elSub.textContent = j.verified? '全部完成' : '部分文件未通过校验';
      elSub.className = 'sub '+(j.verified?'ok':'');
      elGo.textContent = j.verified? '已完成' : '重试';
      elGo.disabled = j.verified;
      var bad=(j.files||[]).filter(function(x){return !x.verified});
      if(bad.length){ fail('以下文件未通过校验：'+bad.map(function(x){return x.id+' ('+x.reason+')'}).join(', ')); }
      else { elNote.textContent='文件已保存到接收方。'; }
    }).catch(function(e){ fail(e.message); elGo.disabled=false; });
  });
})();
</script>
</body>
</html>
`
