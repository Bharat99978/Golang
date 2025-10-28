const startBtn = document.getElementById('startBtn');
const stopBtn = document.getElementById('stopBtn');
const runTestBtn = document.getElementById('runTest');
const logsEl = document.getElementById('logs');
const statusEl = document.getElementById('status');
const speedResultEl = document.getElementById('speedResult');
const manualBitrateInput = document.getElementById('manualBitrate');

let reportInterval = null;
let lastMeasuredMbps = 0;

// helper logging
function appendLog(s) {
  const t = new Date().toLocaleTimeString();
  logsEl.textContent += `[${t}] ${s}\n`;
  logsEl.scrollTop = logsEl.scrollHeight;
}

// fetch server status
async function fetchStatus() {
  try {
    const res = await fetch('/status');
    const js = await res.json();
    statusEl.textContent = js.running ? `Running — uptime: ${js.uptime} — videoKbps: ${js.videoKbps}` : 'Stopped';
    stopBtn.disabled = !js.running;
    startBtn.disabled = js.running;
    if (js.lastMeasuredMbps) {
      lastMeasuredMbps = js.lastMeasuredMbps;
      document.getElementById('manualBitrate').value = Math.floor((lastMeasuredMbps*1000*0.7)-256);
    }
  } catch (e) {
    appendLog('status fetch error: ' + e.message);
  }
}

// small upload speed test using streaming body
async function runUploadTest(sizeMB = 2) {
  speedResultEl.textContent = 'Running upload test...';
  appendLog('starting upload test ' + sizeMB + ' MB');
  const sizeBytes = sizeMB * 1024 * 1024;
  const chunk = 256 * 1024;
  let sent = 0;
  const stream = new ReadableStream({
    start(controller) {
      function push() {
        const toSend = Math.min(chunk, sizeBytes - sent);
        if (toSend <= 0) {
          controller.close();
          return;
        }
        const arr = new Uint8Array(toSend);
        // quick fill
        for (let i = 0; i < toSend; i += 4096) arr[i] = (i + sent) & 255;
        controller.enqueue(arr);
        sent += toSend;
        if (sent < sizeBytes) setTimeout(push, 0);
      }
      push();
    }
  });

  const t0 = performance.now();
  const resp = await fetch('/speedtest', { method: 'POST', body: stream });
  const t1 = performance.now();
  const elapsed = (t1 - t0) / 1000;
  const server = await resp.json().catch(()=>null);
  let mbps = server && server.mbps ? server.mbps : ((sizeBytes*8)/elapsed/1e6);
  speedResultEl.textContent = `Upload ≈ ${mbps.toFixed(2)} Mbps (server: ${server ? server.mbps.toFixed(2) + ' Mbps' : 'n/a'})`;
  lastMeasuredMbps = mbps;
  // set manual bitrate automatically
  const recKbps = Math.floor(mbps*1000*0.7) - 256;
  manualBitrateInput.value = Math.max(2500, recKbps);
  appendLog(`test done: ${mbps.toFixed(2)} Mbps -> recommended ${manualBitrateInput.value} kbps`);
  return mbps;
}

// start streaming; pass client's last measured Mbps to seed server initial bitrate
async function startStream() {
  const streamKey = document.getElementById('streamKey').value.trim();
  const videoUrl = document.getElementById('videoUrl').value.trim();
  if (!streamKey || !videoUrl) {
    alert('streamKey and videoUrl required');
    return;
  }
  startBtn.disabled = true;
  appendLog('requesting server start');
  const body = {
    streamKey,
    videoUrl,
    orientation: document.getElementById('orientation').value,
    mode: document.getElementById('mode').value,
    extraArgs: document.getElementById('extraArgs').value.trim(),
    clientMbps: lastMeasuredMbps || 0,
    resolution: '1080p60'
  };
  const res = await fetch('/start', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify(body) });
  const js = await res.json().catch(()=>null);
  appendLog('start response: ' + JSON.stringify(js));
  fetchStatus();

  // start periodic speed reports every 10s
  if (reportInterval) clearInterval(reportInterval);
  reportInterval = setInterval(async () => {
    // run a small 1MB test in background to get current upload
    try {
      const mbps = await runUploadTest(1);
      // send report to server
      await fetch('/report_speed', { method: 'POST', headers: {'Content-Type':'application/json'}, body: JSON.stringify({ mbps }) });
    } catch (e) {
      appendLog('periodic test/report error: ' + e.message);
    }
  }, 10000);
  stopBtn.disabled = false;
  startBtn.disabled = true;
}

// stop streaming
async function stopStream() {
  appendLog('requesting stop');
  await fetch('/stop', { method: 'POST' }).catch(()=>null);
  fetchStatus();
  if (reportInterval) {
    clearInterval(reportInterval);
    reportInterval = null;
  }
  stopBtn.disabled = true;
  startBtn.disabled = false;
}

document.getElementById('runTest').addEventListener('click', ()=>runUploadTest(2));
startBtn.addEventListener('click', startStream);
stopBtn.addEventListener('click', stopStream);
document.getElementById('refreshStatus').addEventListener('click', fetchStatus);

// poll logs and status
setInterval(async ()=> {
  try {
    const r = await fetch('/logs');
    const text = await r.text();
    logsEl.textContent = text;
    logsEl.scrollTop = logsEl.scrollHeight;
  } catch(e){}
  fetchStatus();
}, 3000);

// initial
fetchStatus();