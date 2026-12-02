const PlayerScale = 1.4;
const INK = '#2b2b2b';
const cv = document.getElementById('cv'), ctx = cv.getContext('2d');
let layout = null, myId = null, ws = null, online = 0, dpr = 1;
let currentScale = 1, currentOx = 0, currentOy = 0;
const players = new Map();

// Режим наблюдателя (headless-браузер на сервере, пишет видео)
const qs = new URLSearchParams(location.search);
const OBSERVER = qs.get('observer') === '1';
const REC_ID = qs.get('rec');
if (OBSERVER) document.body.classList.add('observer');

// Состояние трансляции экрана
let streamerId = "";
let streamerName = "";
let cameraStream = null;
let isStreamingCamera = false;
let cameraTimer = null;
const hiddenVideo = document.createElement('video');
hiddenVideo.muted = true;
hiddenVideo.playsInline = true;

const videoCanvas = document.createElement('canvas');
videoCanvas.width = 360;
videoCanvas.height = 200;
const videoCtx = videoCanvas.getContext('2d');

const remoteImg = new Image();
let hasRemoteFrame = false;

function resize(){
  dpr = window.devicePixelRatio || 1;
  cv.width = innerWidth * dpr; cv.height = innerHeight * dpr;
  cv.style.width = innerWidth + 'px'; cv.style.height = innerHeight + 'px';
}
addEventListener('resize', resize); resize();

/* ---------- Голосовой движок Web Audio (PCM 16 kHz) ---------- */
let audioCtx = null;
let micStream = null;
let micSource = null;
let micProcessor = null;
let isTalking = false;
const remoteAudioPlayers = new Map();

function ensureAudioCtx() {
  if (!audioCtx) {
    const AudioContextClass = window.AudioContext || window.webkitAudioContext;
    audioCtx = new AudioContextClass();
  }
  if (audioCtx.state === 'suspended') {
    audioCtx.resume();
  }
}
addEventListener('click', ensureAudioCtx);
addEventListener('keydown', ensureAudioCtx);

async function toggleTalking() {
  ensureAudioCtx();
  if (isTalking) {
    stopTalking();
  } else {
    await startTalking();
  }
  updateMicUI();
}

async function startTalking() {
  if (isTalking || !ws || ws.readyState !== 1) return;
  try {
    if (!micStream) {
      micStream = await navigator.mediaDevices.getUserMedia({
        audio: {
          channelCount: 1,
          sampleRate: 16000,
          echoCancellation: true,
          noiseSuppression: true,
          autoGainControl: true
        }
      });
    }

    micSource = audioCtx.createMediaStreamSource(micStream);
    micProcessor = audioCtx.createScriptProcessor(2048, 1, 1);

    micProcessor.onaudioprocess = (e) => {
      if (!isTalking || !ws || ws.readyState !== 1) return;
      const inputData = e.inputBuffer.getChannelData(0);
      const inSampleRate = audioCtx.sampleRate;
      const targetSampleRate = 16000;
      const step = inSampleRate / targetSampleRate;
      const outLength = Math.floor(inputData.length / step);

      // Упаковка: [Tag (1 байт)] + [Сырой PCM16 (outLength * 2 байт)]
      const pcm16 = new Int16Array(outLength);
      for (let i = 0; i < outLength; i++) {
        const s = Math.max(-1, Math.min(1, inputData[Math.floor(i * step)]));
        pcm16[i] = s < 0 ? s * 0x8000 : s * 0x7FFF;
      }

      const pcmBytes = new Uint8Array(pcm16.buffer);
      const packet = new Uint8Array(1 + pcmBytes.byteLength);
      packet[0] = 1; // Tag 1 = Audio
      packet.set(pcmBytes, 1);
      ws.send(packet.buffer);
    };

    micSource.connect(micProcessor);
    micProcessor.connect(audioCtx.destination);
    isTalking = true;
  } catch (err) {
    console.warn("Ошибка доступа к микрофону:", err);
    isTalking = false;
  }
}

function stopTalking() {
  if (!isTalking) return;
  isTalking = false;
  if (micProcessor) {
    micProcessor.disconnect();
    micProcessor = null;
  }
  if (micSource) {
    micSource.disconnect();
    micSource = null;
  }
  // Сигнал тишины: Tag 1 + 0x00
  if (ws && ws.readyState === 1) {
    ws.send(new Uint8Array([1, 0]).buffer);
  }
}

function updateMicUI() {
  const statusEl = document.getElementById('micStatus');
  if (statusEl) {
    statusEl.textContent = isTalking ? 'ВКЛ 🎙️' : 'ВЫКЛ';
    statusEl.className = isTalking ? 'mic-on' : '';
  }
}

function playRemotePCM(senderId, rawBytes) {
  ensureAudioCtx();
  if (!rawBytes || rawBytes.byteLength < 2) return;

  const numSamples = Math.floor(rawBytes.byteLength / 2);
  const dataView = new DataView(rawBytes.buffer, rawBytes.byteOffset, numSamples * 2);

  const sampleRate = 16000;
  const audioBuffer = audioCtx.createBuffer(1, numSamples, sampleRate);
  const channelData = audioBuffer.getChannelData(0);

  for (let i = 0; i < numSamples; i++) {
    channelData[i] = dataView.getInt16(i * 2, true) / 32768.0;
  }

  const src = audioCtx.createBufferSource();
  src.buffer = audioBuffer;
  src.connect(audioCtx.destination);
  if (recDest) src.connect(recDest); // звук уходит в запись

  let state = remoteAudioPlayers.get(senderId);
  if (!state) {
    state = { nextPlayTime: 0 };
    remoteAudioPlayers.set(senderId, state);
  }

  const now = audioCtx.currentTime;
  const playTime = Math.max(now, state.nextPlayTime);
  src.start(playTime);
  state.nextPlayTime = playTime + audioBuffer.duration;

  const p = players.get(senderId);
  if (p) p.talkingUntil = performance.now() + (audioBuffer.duration * 1000) + 120;
}

/* ---------- Захват и трансляция Камеры ---------- */
async function toggleCamera() {
  if (isStreamingCamera) {
    stopCameraStream();
  } else {
    if (streamerId && streamerId !== myId) {
      alert("Экран уже занят пользователем " + streamerName + "!");
      return;
    }
    await startCameraStream();
  }
}

async function startCameraStream() {
  try {
    cameraStream = await navigator.mediaDevices.getUserMedia({
      video: { width: { ideal: 480 }, height: { ideal: 270 }, frameRate: { max: 15 } }
    });
    hiddenVideo.srcObject = cameraStream;
    await hiddenVideo.play();

    isStreamingCamera = true;
    send({ type: 'start_screen' });

    // Отправка кадров (~12 кадров в секунду)
    cameraTimer = setInterval(() => {
      if (!isStreamingCamera || !ws || ws.readyState !== 1) return;
      if (hiddenVideo.videoWidth === 0) return;

      videoCtx.drawImage(hiddenVideo, 0, 0, videoCanvas.width, videoCanvas.height);
      videoCanvas.toBlob(blob => {
        if (!blob) return;
        blob.arrayBuffer().then(buf => {
          if (!isStreamingCamera || !ws || ws.readyState !== 1) return;
          const packet = new Uint8Array(1 + buf.byteLength);
          packet[0] = 2; // Tag 2 = Video
          packet.set(new Uint8Array(buf), 1);
          ws.send(packet.buffer);
        });
      }, 'image/jpeg', 0.5);
    }, 80);

  } catch (err) {
    console.error("Ошибка доступа к веб-камере:", err);
    alert("Не удалось включить камеру. Разрешите доступ к веб-камере в браузере.");
  }
}

function stopCameraStream() {
  if (cameraTimer) {
    clearInterval(cameraTimer);
    cameraTimer = null;
  }
  if (cameraStream) {
    cameraStream.getTracks().forEach(t => t.stop());
    cameraStream = null;
  }
  hiddenVideo.srcObject = null;
  isStreamingCamera = false;
  send({ type: 'stop_screen' });
}

/* ---------- Серверная запись ---------- */
let recDest = null, obsRecorder = null, recActive = false, recEndsAt = 0;

// Работает только в браузере-наблюдателе на сервере
async function startObserverRecording() {
  ensureAudioCtx();
  try { await audioCtx.resume(); } catch (e) {}

  recDest = audioCtx.createMediaStreamDestination();

  // Постоянный беззвучный источник: дорожка всегда выдаёт сэмплы, даже если никто не говорит
  const osc = audioCtx.createOscillator();
  const mute = audioCtx.createGain();
  mute.gain.value = 0.0001;
  osc.connect(mute); mute.connect(recDest);
  osc.start();

  // Если контекст всё равно не запустился, пишем только видео
  const audioOk = audioCtx.state === 'running';
  const tracks = [...cv.captureStream(25).getVideoTracks()];
  if (audioOk) tracks.push(...recDest.stream.getAudioTracks());
  const stream = new MediaStream(tracks);

  const mime = audioOk && MediaRecorder.isTypeSupported('video/webm;codecs=vp8,opus')
    ? 'video/webm;codecs=vp8,opus'
    : (MediaRecorder.isTypeSupported('video/webm;codecs=vp8') ? 'video/webm;codecs=vp8' : 'video/webm');

  obsRecorder = new MediaRecorder(stream, { mimeType: mime, videoBitsPerSecond: 2000000 });

  let chain = Promise.resolve();
  obsRecorder.ondataavailable = e => {
    if (!e.data || !e.data.size) return;
    chain = chain
      .then(() => fetch('/api/rec/chunk?id=' + REC_ID, { method: 'POST', body: e.data }))
      .catch(() => {});
  };
  obsRecorder.onstop = () => {
    chain.then(() => fetch('/api/rec/done?id=' + REC_ID, { method: 'POST' }));
  };
  obsRecorder.start(1000);
}

document.getElementById('recBtn').onclick = (e) => {
  send({ type: recActive ? 'rec_stop' : 'rec_start' });
  e.currentTarget.blur();
};

function fmtLeft(ms) {
  const s = Math.max(0, Math.round(ms / 1000));
  return Math.floor(s / 60) + ':' + String(s % 60).padStart(2, '0');
}

function renderRecInfo() {
  const info = document.getElementById('recInfo');
  info.textContent = recActive ? '🔴 Запись · осталось ' + fmtLeft(recEndsAt - Date.now()) : '';
}
setInterval(renderRecInfo, 500);

function onRecStatus(m) {
  if (OBSERVER) {
    if (!m.active && obsRecorder && obsRecorder.state !== 'inactive') {
      obsRecorder.requestData(); // сбросить накопленный буфер
      obsRecorder.stop();
    }
    return;
  }
  const wasActive = recActive;
  recActive = m.active;
  recEndsAt = m.endsAt || 0;
  const btn = document.getElementById('recBtn');
  btn.classList.toggle('on', m.active);
  btn.textContent = m.active ? '⏹ Остановить' : '⏺ Записать';
  renderRecInfo();
  // Запись закончилась — обновим список, если он открыт
  if (wasActive && !m.active && !document.getElementById('recPanel').hidden) {
    setTimeout(loadRecList, 5000);
  }
}

/* ---------- Список записей ---------- */
const recPanel = document.getElementById('recPanel');

function fmtSize(b) {
  return b > 1048576 ? (b / 1048576).toFixed(1) + ' МБ' : Math.max(1, Math.round(b / 1024)) + ' КБ';
}

async function loadRecList() {
  const box = document.getElementById('recList');
  try {
    const items = await (await fetch('/api/rec/list')).json();
    if (!items.length) { box.textContent = 'Записей пока нет'; return; }
    box.innerHTML = '';
    let lastDay = '';
    for (const it of items) { // сервер уже отсортировал: новые сверху
      const d = new Date(it.time);
      const day = d.toLocaleDateString('ru-RU', { day: 'numeric', month: 'long', year: 'numeric' });
      if (day !== lastDay) {
        lastDay = day;
        const h = document.createElement('div');
        h.className = 'day';
        h.textContent = day;
        box.appendChild(h);
      }
      const row = document.createElement('div');
      row.className = 'item';
      const info = document.createElement('div');
      const time = d.toLocaleTimeString('ru-RU', { hour: '2-digit', minute: '2-digit' });
      info.innerHTML = '<b>' + time + '</b> <small>' + fmtSize(it.size) + '</small>';
      const a = document.createElement('a');
      a.textContent = 'Скачать';
      a.href = '/api/rec/download?name=' + encodeURIComponent(it.name);
      a.download = it.name;
      row.append(info, a);
      box.appendChild(row);
    }
  } catch (e) {
    box.textContent = 'Не удалось загрузить список';
  }
}

document.getElementById('filesBtn').onclick = (e) => {
  recPanel.hidden = !recPanel.hidden;
  if (!recPanel.hidden) loadRecList();
  e.currentTarget.blur();
};
document.getElementById('recClose').onclick = () => { recPanel.hidden = true; };

/* ---------- Вход и WebSocket ---------- */
const nameInput = document.getElementById('name');
nameInput.value = localStorage.getItem('partyName') || '';
if (!OBSERVER) nameInput.focus();
document.getElementById('go').onclick = join;
nameInput.addEventListener('keydown', e => { if (e.key === 'Enter') join(); });

function join(){
  ensureAudioCtx();
  const name = nameInput.value.trim();
  if (!OBSERVER) localStorage.setItem('partyName', name);
  nameInput.blur();
  document.getElementById('err').textContent = '';

  ws = new WebSocket((location.protocol === 'https:' ? 'wss://' : 'ws://') + location.host + '/ws');
  ws.binaryType = 'arraybuffer';

  ws.onopen = () => ws.send(JSON.stringify({type:'join', name, observer: OBSERVER}));

  ws.onmessage = e => {
    // 1) Бинарные пакеты
    if (e.data instanceof ArrayBuffer) {
      const view = new DataView(e.data);
      const tag = view.getUint8(0);
      const idLen = view.getUint8(1);
      const idBytes = new Uint8Array(e.data, 2, idLen);
      const senderId = new TextDecoder().decode(idBytes);
      const payload = new Uint8Array(e.data, 2 + idLen);

      if (tag === 1) { // Аудио
        if (payload.byteLength === 1 && payload[0] === 0) {
          const p = players.get(senderId);
          if (p) p.talkingUntil = 0;
          return;
        }
        playRemotePCM(senderId, payload);
      } else if (tag === 2) { // Видео
        const blob = new Blob([payload], { type: 'image/jpeg' });
        const oldSrc = remoteImg.src;
        remoteImg.src = URL.createObjectURL(blob);
        remoteImg.onload = () => {
          hasRemoteFrame = true;
          if (oldSrc && oldSrc.startsWith('blob:')) URL.revokeObjectURL(oldSrc);
        };
      }
      return;
    }

    // 2) Текстовые JSON-пакеты
    const m = JSON.parse(e.data);
    if (m.type === 'welcome') {
      myId = m.id;
      layout = m.layout;
      streamerId = m.layout.screen.streamerId || "";
      streamerName = m.layout.screen.streamerName || "";
      document.getElementById('join').style.display = 'none';
      if (OBSERVER) startObserverRecording();
    } else if (m.type === 'state') {
      applyState(m);
      streamerId = m.streamerId || "";
      streamerName = m.streamerName || "";
      if (!streamerId) {
        hasRemoteFrame = false;
      }
    } else if (m.type === 'screen_status') {
      streamerId = m.active ? m.streamerId : "";
      streamerName = m.active ? m.streamerName : "";
      if (!m.active) {
        hasRemoteFrame = false;
        if (isStreamingCamera) stopCameraStream();
      }
    } else if (m.type === 'rec_status') {
      onRecStatus(m);
    } else if (m.type === 'rec_error') {
      alert(m.text);
    }
  };

  ws.onclose = () => {
    stopTalking();
    stopCameraStream();
    updateMicUI();
    if (OBSERVER) return;
    document.getElementById('join').style.display = 'flex';
    document.getElementById('err').textContent = 'Соединение потеряно. Нажми «Войти» ещё раз.';
  };
}

function hash(s) {
  let h = 0;
  for (const c of s) h = (h * 31 + c.charCodeAt(0)) | 0;
  return (Math.abs(h) % 1000) / 100;
}

function applyState(m) {
  online = m.players.length;
  const seen = new Set();
  for (const s of m.players) {
    seen.add(s.id);
    const p = players.get(s.id);
    if (!p) players.set(s.id, { ...s, rx: s.x, ry: s.y, seed: hash(s.id) });
    else Object.assign(p, s);
  }
  for (const id of [...players.keys()]) {
    if (!seen.has(id)) {
      players.delete(id);
      remoteAudioPlayers.delete(id);
    }
  }
}

/* ---------- Управление и Клик по кнопке экрана ---------- */
const keys = { up: false, down: false, left: false, right: false };
const keyMap = {
  ArrowUp: 'up', ArrowDown: 'down', ArrowLeft: 'left', ArrowRight: 'right',
  KeyW: 'up', KeyS: 'down', KeyA: 'left', KeyD: 'right'
};

function send(o) {
  if (ws && ws.readyState === 1) ws.send(JSON.stringify(o));
}
function sendInput() {
  send({ type: 'input', ...keys });
}
function act(a) {
  send({ type: 'action', action: a });
}

addEventListener('keydown', e => {
  if (!myId || OBSERVER || document.activeElement === nameInput) return;
  if (e.code === 'Space') {
    e.preventDefault();
    if (!e.repeat) toggleTalking();
    return;
  }
  const k = keyMap[e.code];
  if (k) {
    e.preventDefault();
    if (!keys[k]) {
      keys[k] = true;
      sendInput();
    }
    return;
  }
  if (e.repeat) return;
  if (e.code === 'Digit1') act('dance');
  if (e.code === 'Digit2') act('sparkler');
  if (e.code === 'Digit3') act('champagne');
});

addEventListener('keyup', e => {
  const k = keyMap[e.code];
  if (k && keys[k]) {
    keys[k] = false;
    sendInput();
  }
});

addEventListener('blur', () => {
  for (const k in keys) keys[k] = false;
  sendInput();
});

function getScreenBtnRect() {
  if (!layout) return { x: 0, y: 0, w: 0, h: 0 };
  const s = layout.screen;
  const btnW = 160, btnH = 32;
  return {
    x: s.x + (s.w - btnW) / 2,
    y: s.y + s.h - 42,
    w: btnW,
    h: btnH
  };
}

function getCanvasCoords(e) {
  const r = cv.getBoundingClientRect();
  const screenX = (e.clientX - r.left);
  const screenY = (e.clientY - r.top);
  const worldX = (screenX - currentOx) / currentScale;
  const worldY = (screenY - currentOy) / currentScale;
  return { worldX, worldY };
}

cv.addEventListener('mousemove', e => {
  if (!layout) return;
  const { worldX, worldY } = getCanvasCoords(e);
  const b = getScreenBtnRect();
  const isHover = (worldX >= b.x && worldX <= b.x + b.w && worldY >= b.y && worldY <= b.y + b.h);
  cv.style.cursor = isHover ? 'pointer' : 'default';
});

cv.addEventListener('click', e => {
  if (!layout || !myId || OBSERVER) return;
  const { worldX, worldY } = getCanvasCoords(e);
  const b = getScreenBtnRect();
  if (worldX >= b.x && worldX <= b.x + b.w && worldY >= b.y && worldY <= b.y + b.h) {
    toggleCamera();
  }
});

/* ---------- Отрисовка декораций ---------- */
function rr(x, y, w, h, r) {
  ctx.beginPath();
  ctx.moveTo(x + r, y);
  ctx.arcTo(x + w, y, x + w, y + h, r);
  ctx.arcTo(x + w, y + h, x, y + h, r);
  ctx.arcTo(x, y + h, x, y, r);
  ctx.arcTo(x, y, x + w, y, r);
  ctx.closePath();
}
function ell(x, y, rx, ry) {
  ctx.beginPath();
  ctx.ellipse(x, y, rx, ry, 0, 0, Math.PI * 2);
}
function circ(x, y, r) {
  ctx.beginPath();
  ctx.arc(x, y, r, 0, Math.PI * 2);
}
function line(x1, y1, x2, y2) {
  ctx.beginPath();
  ctx.moveTo(x1, y1);
  ctx.lineTo(x2, y2);
  ctx.stroke();
}
function star(x, y, r, c) {
  ctx.beginPath();
  for (let i = 0; i < 10; i++) {
    const a = -Math.PI / 2 + i * Math.PI / 5;
    const rad = i % 2 ? r * 0.45 : r;
    ctx.lineTo(x + Math.cos(a) * rad, y + Math.sin(a) * rad);
  }
  ctx.closePath();
  ctx.fillStyle = c;
  ctx.fill();
  ctx.strokeStyle = INK;
  ctx.lineWidth = 2;
  ctx.stroke();
}

function drawStage(r, t) {
  ctx.fillStyle = 'rgba(0,0,0,.12)';
  rr(r.x + 6, r.y + 12, r.w, r.h + 16, 22);
  ctx.fill();
  ctx.fillStyle = '#b89f80';
  rr(r.x, r.y + 20, r.w, r.h, 22);
  ctx.fill();
  ctx.strokeStyle = INK;
  ctx.lineWidth = 3;
  ctx.stroke();
  ctx.fillStyle = '#dcc9ae';
  rr(r.x, r.y, r.w, r.h, 22);
  ctx.fill();
  ctx.stroke();
  for (const [fx, ph] of [[0.3, 0], [0.7, 1.7]]) {
    const cx = r.x + r.w * fx + Math.sin(t / 1200 + ph) * 90;
    const cy = r.y + r.h * 0.62;
    const g = ctx.createRadialGradient(cx, cy, 0, cx, cy, 100);
    g.addColorStop(0, 'rgba(255,240,180,.6)');
    g.addColorStop(1, 'rgba(255,240,180,0)');
    ctx.fillStyle = g;
    circ(cx, cy, 100);
    ctx.fill();
  }
  ctx.fillStyle = 'rgba(0,0,0,.35)';
  ctx.font = '700 13px system-ui';
  ctx.textAlign = 'center';
  ctx.fillText('С Ц Е Н А', r.x + r.w / 2, r.y + r.h + 14);
}

function drawScreen(s, t) {
  ctx.strokeStyle = INK;
  ctx.lineWidth = 3.5;
  line(s.x + 36, s.y + s.h, s.x + 36, s.y + s.h + 24);
  line(s.x + s.w - 36, s.y + s.h, s.x + s.w - 36, s.y + s.h + 24);
  ctx.fillStyle = '#2b2b30';
  rr(s.x, s.y, s.w, s.h, 10);
  ctx.fill();

  const ix = s.x + 10, iy = s.y + 10, iw = s.w - 20, ih = s.h - 20;
  ctx.save();
  rr(ix, iy, iw, ih, 6);
  ctx.clip();

  const hasStream = (streamerId !== "");
  const isMeStreaming = hasStream && (streamerId === myId);

  if (isMeStreaming && hiddenVideo.readyState >= 2) {
    ctx.save();
    ctx.translate(ix + iw, iy);
    ctx.scale(-1, 1);
    ctx.drawImage(hiddenVideo, 0, 0, iw, ih);
    ctx.restore();
  } else if (hasStream && hasRemoteFrame) {
    ctx.drawImage(remoteImg, ix, iy, iw, ih);
  } else {
    ctx.fillStyle = '#141417';
    ctx.fillRect(ix, iy, iw, ih);
    ctx.fillStyle = 'rgba(255,255,255,.05)';
    ctx.beginPath();
    ctx.moveTo(ix, iy);
    ctx.lineTo(ix + iw * 0.35, iy);
    ctx.lineTo(ix + iw * 0.15, iy + ih);
    ctx.lineTo(ix, iy + ih);
    ctx.fill();
    ctx.fillStyle = '#5a5a62';
    ctx.font = '16px system-ui';
    ctx.textAlign = 'center';
    ctx.fillText(hasStream ? 'подключение камеры…' : 'экран свободен', s.x + s.w / 2, s.y + s.h / 2 - 14);
  }

  // Бейдж ведущего на экране
  if (hasStream) {
    ctx.font = '600 12px system-ui';
    ctx.fillStyle = 'rgba(0,0,0,0.6)';
    rr(ix + 10, iy + 10, ctx.measureText("Ведущий: " + streamerName).width + 24, 24, 6);
    ctx.fill();
    ctx.fillStyle = '#2ec4b6';
    circ(ix + 20, iy + 22, 4);
    ctx.fill();
    ctx.fillStyle = '#ffffff';
    ctx.textAlign = 'left';
    ctx.fillText("Ведущий: " + streamerName, ix + 28, iy + 26);
  }

  // Кнопка на экране
  const b = getScreenBtnRect();
  let btnColor = '#3f9a62';
  let btnText = '📹 Вывести камеру';

  if (isMeStreaming) {
    btnColor = '#d90429';
    btnText = '⏹ Выключить камеру';
  } else if (hasStream) {
    btnColor = '#555560';
    btnText = '🔒 Занято: ' + streamerName;
  }

  ctx.fillStyle = btnColor;
  rr(b.x, b.y, b.w, b.h, 8);
  ctx.fill();
  ctx.strokeStyle = INK;
  ctx.lineWidth = 2;
  ctx.stroke();
  ctx.fillStyle = '#ffffff';
  ctx.font = 'bold 12px system-ui';
  ctx.textAlign = 'center';
  ctx.fillText(btnText, b.x + b.w / 2, b.y + 20);

  ctx.restore();

  ctx.fillStyle = hasStream ? '#2ec4b6' : `rgba(255,60,60,${0.45 + 0.4 * Math.sin(t / 400)})`;
  circ(s.x + s.w - 22, s.y + s.h - 20, 4);
  ctx.fill();
}

function drawDanceFloor(r, t) {
  const n = 60, cols = Math.round(r.w / n), rows = Math.round(r.h / n);
  const pal = ['#ff8fab', '#ffd166', '#8ecae6', '#b5e48c', '#cdb4db'];
  const beat = Math.floor(t / 500);
  ctx.fillStyle = 'rgba(0,0,0,.12)';
  rr(r.x + 6, r.y + 8, r.w, r.h, 12);
  ctx.fill();
  ctx.fillStyle = '#3a3346';
  rr(r.x, r.y, r.w, r.h, 10);
  ctx.fill();
  for (let i = 0; i < cols; i++) {
    for (let j = 0; j < rows; j++) {
      ctx.fillStyle = pal[(i * 3 + j * 7 + beat) % pal.length];
      ctx.globalAlpha = ((i + j + beat) % 3 === 0) ? 0.95 : 0.5;
      ctx.fillRect(r.x + i * n + 2, r.y + j * n + 2, n - 4, n - 4);
    }
  }
  ctx.globalAlpha = 1;
  ctx.strokeStyle = INK;
  ctx.lineWidth = 3;
  rr(r.x, r.y, r.w, r.h, 10);
  ctx.stroke();
  ctx.fillStyle = 'rgba(0,0,0,.3)';
  ctx.font = '700 13px system-ui';
  ctx.textAlign = 'center';
  ctx.fillText('Т А Н Ц П О Л', r.x + r.w / 2, r.y + r.h + 22);
}

function gift(x, y, s, c) {
  ctx.fillStyle = c;
  ctx.fillRect(x, y - s, s, s);
  ctx.strokeStyle = INK;
  ctx.lineWidth = 2.5;
  ctx.strokeRect(x, y - s, s, s);
  ctx.strokeStyle = '#ffd166';
  ctx.lineWidth = 3.5;
  line(x + s / 2, y - s, x + s / 2, y);
  line(x, y - s / 2, x + s, y - s / 2);
}

const LIGHTS = [
  [-56, -48], [-11, -56], [36, -48], [73, -42],
  [-42, -115], [3, -129], [42, -118],
  [-25, -174], [22, -179], [0, -207]
];

function drawTree(tr, t) {
  const x = tr.x, y = tr.y;
  ctx.fillStyle = 'rgba(0,0,0,.15)';
  ell(x, y, 92, 20);
  ctx.fill();
  ctx.fillStyle = '#8a5a3b';
  ctx.fillRect(x - 11, y - 39, 22, 36);
  ctx.strokeStyle = INK;
  ctx.lineWidth = 3;
  ctx.strokeRect(x - 11, y - 39, 22, 36);
  for (const [by, hw, h] of [[y - 31, 101, 115], [y - 98, 81, 98], [y - 157, 62, 87]]) {
    ctx.beginPath();
    ctx.moveTo(x - hw, by);
    ctx.lineTo(x + hw, by);
    ctx.lineTo(x, by - h);
    ctx.closePath();
    ctx.fillStyle = '#3f9a62';
    ctx.fill();
    ctx.strokeStyle = INK;
    ctx.lineWidth = 3;
    ctx.stroke();
  }
  const cols = ['#ff4d6d', '#ffd166', '#4cc9f0', '#ffffff'];
  LIGHTS.forEach(([dx, dy], i) => {
    const on = ((i + Math.floor(t / 400)) % 3) !== 0;
    ctx.fillStyle = on ? cols[i % 4] : 'rgba(255,255,255,.25)';
    circ(x + dx, y + dy, 5.5);
    ctx.fill();
  });
  star(x, y - 246, 18, '#ffd166');
  gift(x - 84, y + 3, 31, '#e8604c');
  gift(x + 56, y + 8, 25, '#5aa9e6');
}

function drawTable(r) {
  const topH = r.h - 30, cy = r.y + topH / 2;
  ctx.fillStyle = 'rgba(0,0,0,.15)';
  ell(r.x + r.w / 2, r.y + r.h + 3, r.w / 2 + 16, 16);
  ctx.fill();
  ctx.strokeStyle = INK;
  ctx.lineWidth = 4;
  line(r.x + 22, r.y + topH, r.x + 22, r.y + r.h);
  line(r.x + r.w - 22, r.y + topH, r.x + r.w - 22, r.y + r.h);
  ctx.lineWidth = 3;
  ctx.fillStyle = '#fffaf3';
  rr(r.x - 5, r.y, r.w + 10, topH, 10);
  ctx.fill();
  ctx.stroke();
  ctx.fillStyle = '#e8604c';
  rr(r.x - 5, r.y + topH - 8, r.w + 10, 22, 5);
  ctx.fill();
  ctx.stroke();

  const plate = (px, food) => {
    ctx.fillStyle = '#fff';
    ell(px, cy, 28, 18);
    ctx.fill();
    ctx.lineWidth = 2.5;
    ctx.strokeStyle = INK;
    ctx.stroke();
    food(px);
  };
  plate(r.x + r.w * 0.12, px => {
    ctx.fillStyle = '#ff9f1c';
    for (const [dx, dy] of [[-8, -3], [7, -4], [0, 5]]) {
      circ(px + dx, cy + dy, 7);
      ctx.fill();
    }
  });
  plate(r.x + r.w * 0.30, px => {
    ctx.fillStyle = '#f6e7a1';
    ell(px, cy, 18, 11);
    ctx.fill();
    ctx.fillStyle = '#6ab04c';
    for (const dx of [-7, 0, 7]) {
      circ(px + dx, cy - 1, 2.5);
      ctx.fill();
    }
  });
  plate(r.x + r.w * 0.68, px => {
    ctx.fillStyle = '#f4d58d';
    ctx.fillRect(px - 14, cy - 7, 11, 11);
    ctx.fillRect(px + 3, cy - 6, 11, 11);
    ctx.fillStyle = '#e63946';
    circ(px - 8, cy - 3, 3);
    ctx.fill();
    circ(px + 8, cy - 2, 3);
    ctx.fill();
  });

  const cx = r.x + r.w * 0.49;
  ctx.fillStyle = '#ffafcc';
  rr(cx - 28, cy - 22, 56, 30, 5);
  ctx.fill();
  ctx.lineWidth = 2.5;
  ctx.stroke();
  ctx.fillStyle = '#ffe5ec';
  ell(cx, cy - 22, 28, 7);
  ctx.fill();
  ctx.stroke();
  ctx.strokeStyle = '#e63946';
  ctx.lineWidth = 3;
  line(cx, cy - 25, cx, cy - 42);
  ctx.fillStyle = '#ffd166';
  ell(cx, cy - 47, 3.5, 5.5);
  ctx.fill();

  const bx = r.x + r.w * 0.86;
  ctx.fillStyle = '#1f5f3a';
  ctx.strokeStyle = INK;
  ctx.lineWidth = 2.5;
  rr(bx - 10, cy - 30, 20, 39, 5);
  ctx.fill();
  ctx.stroke();
  ctx.fillRect(bx - 4, cy - 47, 8, 18);
  ctx.strokeRect(bx - 4, cy - 47, 8, 18);
  ctx.fillStyle = '#ffd166';
  ctx.fillRect(bx - 5, cy - 50, 10, 8);
  for (const gx of [r.x + r.w * 0.77, r.x + r.w * 0.95]) {
    ctx.beginPath();
    ctx.moveTo(gx - 5, cy - 19);
    ctx.lineTo(gx + 5, cy - 19);
    ctx.lineTo(gx + 3, cy - 3);
    ctx.lineTo(gx - 3, cy - 3);
    ctx.closePath();
    ctx.fillStyle = 'rgba(255,214,102,.9)';
    ctx.fill();
    ctx.lineWidth = 2;
    ctx.stroke();
    line(gx, cy - 3, gx, cy + 5);
    line(gx - 4, cy + 5, gx + 4, cy + 5);
  }
}

/* ---------- Юниты ---------- */
function drawSparkler(hx, hy, dir){
  const tx = hx + dir*8, ty = hy - 16;
  ctx.strokeStyle = '#8a8a8a'; ctx.lineWidth = 1.5; line(hx, hy, tx, ty);
  const g = ctx.createRadialGradient(tx,ty,0,tx,ty,24);
  g.addColorStop(0,'rgba(255,235,160,.95)'); g.addColorStop(1,'rgba(255,200,80,0)');
  ctx.fillStyle = g; circ(tx, ty, 24); ctx.fill();
  ctx.lineWidth = 1.2;
  for (let i=0;i<20;i++){
    const a = Math.random()*Math.PI*2, l = 5 + Math.random()*16;
    ctx.strokeStyle = `hsl(${30 + Math.random()*30},100%,${50 + Math.random()*25}%)`;
    line(tx + Math.cos(a)*2, ty + Math.sin(a)*2, tx + Math.cos(a)*l, ty + Math.sin(a)*l);
  }
  ctx.strokeStyle = INK;
}

function drawGlass(hx, hy, dir, sip, ph){
  ctx.save(); ctx.translate(hx, hy); ctx.rotate(-sip*1.1*dir);
  ctx.strokeStyle = INK; ctx.lineWidth = 1.5;
  ctx.beginPath(); ctx.moveTo(-3.5,-14); ctx.lineTo(3.5,-14); ctx.lineTo(2,-2); ctx.lineTo(-2,-2); ctx.closePath();
  ctx.fillStyle = 'rgba(255,214,102,.95)'; ctx.fill(); ctx.stroke();
  line(0,-2,0,4); line(-3,4,3,4);
  if (sip < 0.2){
    for (let i=0;i<3;i++){
      const k = (ph*1.2 + i/3) % 1;
      ctx.fillStyle = `rgba(230,180,60,${1-k})`;
      circ(Math.sin(ph*5 + i)*2, -16 - k*14, 1.6); ctx.fill();
    }
  }
  ctx.restore();
}

function drawPlayer(p, t){
  const ph = t/1000 + p.seed, dir = p.dir < 0 ? -1 : 1, a = p.action;
  let bob = 0, tilt = 0, headTilt = 0, legB = 0, legF = 0, armB = 0.3, armF = 0.3, sip = 0;

  if (p.moving){
    const s = Math.sin(ph*12);
    legB = s*0.55; legF = -s*0.55; armB = 0.3 - s*0.5; armF = 0.3 + s*0.5;
    bob = -Math.abs(Math.cos(ph*12))*2;
  }
  if (a === 'dance'){
    const s = Math.sin(ph*9);
    bob = -Math.abs(s)*7; tilt = Math.sin(ph*4.5)*0.25;
    legB = Math.max(0, s)*0.9; legF = -Math.max(0, -s)*0.9;
    armB = -(2.1 + s*0.5); armF = 2.1 - s*0.5;
  } else if (a === 'sparkler'){
    armF = 2.2 + Math.sin(ph*3)*0.35;
  } else if (a === 'champagne'){
    const c = (ph % 2.4) / 2.4;
    sip = (c > 0.35 && c < 0.85) ? Math.sin((c - 0.35)/0.5*Math.PI) : 0;
    armF = 0.9 + sip*1.5; headTilt = -sip*0.25;
  }

  ctx.save();
  ctx.translate(p.rx, p.ry);
  ctx.scale(PlayerScale, PlayerScale);

  ctx.fillStyle = 'rgba(0,0,0,.18)'; ell(0, 0, 13, 5); ctx.fill();

  // Иконка микрофона при разговоре
  const isSpeaking = (p.id === myId && isTalking) || (p.talkingUntil && performance.now() < p.talkingUntil);
  if (isSpeaking) {
    ctx.save();
    ctx.fillStyle = '#ff7b00';
    ctx.strokeStyle = '#ff7b00';
    ctx.lineWidth = 1.8;
    ctx.lineCap = 'round';

    ctx.beginPath();
    ctx.moveTo(-7, -100);
    ctx.lineTo(-4, -100);
    ctx.lineTo(0, -104);
    ctx.lineTo(0, -92);
    ctx.lineTo(-4, -96);
    ctx.lineTo(-7, -96);
    ctx.closePath();
    ctx.fill();

    ctx.beginPath();
    ctx.arc(0, -98, 4, -Math.PI / 3, Math.PI / 3);
    ctx.stroke();

    ctx.beginPath();
    ctx.arc(0, -98, 7.5, -Math.PI / 3, Math.PI / 3);
    ctx.stroke();

    ctx.restore();
  }

  // Бейдж с именем
  ctx.font = '600 12px system-ui'; ctx.textAlign = 'center';
  const isMe = (p.id === myId);
  const isCurrentSpeaker = (p.id === streamerId);
  const tagPrefix = isCurrentSpeaker ? "🎬 " : "";
  const nameText = tagPrefix + p.name;
  const w = ctx.measureText(nameText).width + 12;

  ctx.fillStyle = isCurrentSpeaker ? '#2ec4b6' : (isMe ? 'rgba(255,209,102,.95)' : 'rgba(255,255,255,.85)');
  rr(-w/2, -88, w, 17, 8); ctx.fill();
  ctx.fillStyle = isCurrentSpeaker ? '#fff' : INK;
  ctx.fillText(nameText, 0, -75.5);

  ctx.translate(0, bob);
  ctx.lineCap = 'round'; ctx.lineJoin = 'round'; ctx.strokeStyle = INK;

  const H = -14;
  ctx.lineWidth = 3;
  const leg = (hx, an) => {
    const fx = hx + Math.sin(an)*13*dir, fy = H + Math.cos(an)*13;
    ctx.beginPath(); ctx.moveTo(hx, H); ctx.lineTo(fx, fy); ctx.lineTo(fx + 4*dir, fy); ctx.stroke();
  };
  leg(-3*dir, legB); leg(3*dir, legF);

  ctx.save(); ctx.translate(0, H); ctx.rotate(tilt);
  const sh = -12;
  const arm = (sx, an) => {
    const ex = sx + Math.sin(an)*14*dir, ey = sh + Math.cos(an)*14;
    ctx.beginPath(); ctx.moveTo(sx, sh); ctx.lineTo(ex, ey); ctx.stroke();
    return [ex, ey];
  };
  ctx.lineWidth = 3; arm(-4*dir, armB);

  ctx.fillStyle = p.color; ell(0, -8, 8, 11); ctx.fill(); ctx.lineWidth = 2.5; ctx.stroke();

  ctx.save(); ctx.translate(0, -30); ctx.rotate(headTilt*dir);
  circ(0, 0, 15); ctx.fillStyle = p.color; ctx.fill(); ctx.stroke();
  ctx.fillStyle = INK; circ(dir*3, -3, 2.3); ctx.fill(); circ(dir*9, -3, 2.3); ctx.fill();
  if (a){ ctx.lineWidth = 2; ctx.beginPath(); ctx.arc(dir*6, 3, 4, 0.15*Math.PI, 0.85*Math.PI); ctx.stroke(); }
  ctx.restore();

  ctx.lineWidth = 3;
  const [hx, hy] = arm(4*dir, armF);
  if (a === 'sparkler') drawSparkler(hx, hy, dir);
  if (a === 'champagne') drawGlass(hx, hy, dir, sip, ph);
  ctx.restore();

  if (a === 'dance'){
    ctx.font = '16px system-ui'; ctx.textAlign = 'center';
    for (let i=0;i<2;i++){
      const k = (ph*0.7 + i*0.5) % 1;
      ctx.fillStyle = `rgba(70,40,110,${1-k})`;
      ctx.fillText(i ? '♫' : '♪', (i ? -1 : 1)*(22 + k*8), -50 - k*28);
    }
  }
  ctx.restore();
}

/* ---------- Главный цикл отрисовки ---------- */
function drawWorld(t){
  const L = layout;
  ctx.fillStyle = '#f6f0e6'; rr(0, 0, L.w, L.h, 24); ctx.fill();
  ctx.fillStyle = 'rgba(0,0,0,.05)';
  for (let x=40; x<L.w; x+=40) for (let y=40; y<L.h; y+=40) ctx.fillRect(x-1, y-1, 2, 2);

  drawDanceFloor(L.danceFloor, t);
  drawStage(L.stage, t);
  drawScreen(L.screen, t);

  const ents = [
    {y: L.tree.y, d: () => drawTree(L.tree, t)},
    {y: L.table.y + L.table.h, d: () => drawTable(L.table)},
  ];
  for (const p of players.values()) ents.push({y: p.ry, d: () => drawPlayer(p, t)});
  ents.sort((a, b) => a.y - b.y).forEach(e => e.d());

  ctx.strokeStyle = 'rgba(0,0,0,.18)'; ctx.lineWidth = 4; rr(2, 2, L.w-4, L.h-4, 22); ctx.stroke();
}

let last = performance.now();
function frame(now){
  const dt = Math.min(0.1, (now - last)/1000); last = now;
  ctx.setTransform(1,0,0,1,0,0);
  ctx.fillStyle = '#2a2633'; ctx.fillRect(0, 0, cv.width, cv.height);
  if (layout){
    currentScale = Math.min(innerWidth/layout.w, innerHeight/layout.h) * 0.97;
    currentOx = (innerWidth - layout.w*currentScale)/2;
    currentOy = (innerHeight - layout.h*currentScale)/2;

    ctx.setTransform(dpr*currentScale, 0, 0, dpr*currentScale, dpr*currentOx, dpr*currentOy);
    const k = Math.min(1, dt*15);
    for (const p of players.values()){ p.rx += (p.x - p.rx)*k; p.ry += (p.y - p.ry)*k; }
    drawWorld(now);
  }
  document.getElementById('online').textContent = online;
  requestAnimationFrame(frame);
}
requestAnimationFrame(frame);

// Наблюдатель на сервере входит сам, без окна с именем
if (OBSERVER) join();