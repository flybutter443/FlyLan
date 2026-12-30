'use strict';
// Screen wall page. One RTCPeerConnection per PC, straight to that PC's
// agent; the server only relays offers and answers over /ws/viewer.

const $ = (id) => document.getElementById(id);
const wallEl = $('wall');
const tiles = new Map(); // agent id → Tile
let agents = [];
let ws = null;
let focusTile = null;
let sessionSeq = 0;

// The ticket from the console link authorises this page and its socket.
const ticket = new URLSearchParams(location.search).get('t') || '';
let wsFails = 0;
let expired = false;
let canControl = false; // this link may use keyboard and mouse (server says so)
let controlling = false;
// Outside viewers (0.7.0): the center tells this page its own address and
// how to reach the relay; each PC is watched over the LAN or from outside.
let you = '';
let relay = null;
// PCs an "outside" connection reached straight over private LAN addresses:
// same network after all (e.g. this page reached the center over IPv6).
const lanSeen = new Set();

const prefs = loadPrefs();
// 画质 settings (0.8.0): saved on the center, entries left out = default.
let quality = {};
let qualityPcs = {}; // single-PC settings by agent id (0.9.0): fields set there win
let stateFilter = ''; // '' = all, '__none__' = no recognised state, else label (1.1.0)

// Inside FlyButter the page runs on an opaque origin where localStorage
// throws, so view settings also live in the URL hash.
function loadPrefs() {
  const p = { cols: 'auto', onlyOnline: false, stats: false, net: 'auto' };
  try { Object.assign(p, JSON.parse(localStorage.getItem('sw-prefs') || '{}')); } catch {}
  const h = new URLSearchParams(location.hash.slice(1));
  if (h.has('cols')) p.cols = h.get('cols');
  if (h.has('online')) p.onlyOnline = h.get('online') === '1';
  if (h.has('stats')) p.stats = h.get('stats') === '1';
  if (h.has('dest')) p.destPath = h.get('dest');
  if (['auto', 'lan', 'wan'].includes(h.get('net'))) p.net = h.get('net');
  if (h.has('fb')) p.fb = h.get('fb');
  return p;
}
function savePrefs() {
  try { localStorage.setItem('sw-prefs', JSON.stringify(prefs)); } catch {}
  const h = new URLSearchParams({ cols: prefs.cols, online: prefs.onlyOnline ? '1' : '0', stats: prefs.stats ? '1' : '0', net: prefs.net });
  if (prefs.destPath) h.set('dest', prefs.destPath);
  if (prefs.fb) h.set('fb', prefs.fb);
  try { history.replaceState(null, '', '#' + h.toString()); } catch {}
}
function displayName(a) { return a.alias || a.name; }

// ---------- LAN or outside ----------

function isPrivateIP(ip) {
  ip = String(ip || '');
  return /^(10\.|127\.|192\.168\.|169\.254\.|172\.(1[6-9]|2\d|3[01])\.|100\.(6[4-9]|[7-9]\d|1[01]\d|12[0-7])\.)/.test(ip) ||
    /^(::1$|f[cd]|fe80)/i.test(ip);
}
// Auto: the same public address as the PC (or both inside private
// networks) means the same LAN; anything else is outside.
function outsideAuto(agent) {
  const a = agent.addr || '', y = you || '';
  if (!a || !y || a === y) return false;
  return !(isPrivateIP(a) && isPrivateIP(y));
}
// netPlan says how to reach a PC: { wan, why } — why explains an outside
// PC that has to be tried the LAN way anyway.
function netPlan(agent) {
  const want = prefs.net === 'wan' || (prefs.net === 'auto' && outsideAuto(agent) && !lanSeen.has(agent.id));
  if (!want) return { wan: false };
  if (!versionAtLeast(agent.version, '0.7.0')) return { wan: false, why: '这台电脑的被控端版本旧（' + (agent.version || '?') + '），外网看不了，等它自动更新到 0.7.0' };
  if (!relay) return { wan: false, why: '中心没有开外网中转（内核要 v0.8.7 以上，控制台「FlyLan 远控」页可以看原因）' };
  return { wan: true };
}
const WAN_STEPS = ['直连', '中转', '中转（TCP）'];

// ---------- signalling ----------

function connectWS() {
  const u = new URL('ws/viewer', location.href);
  u.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:';
  u.search = '?t=' + encodeURIComponent(ticket);
  u.hash = '';
  ws = new WebSocket(u.toString());
  ws.onopen = () => { wsFails = 0; };
  ws.onmessage = (e) => {
    let m; try { m = JSON.parse(e.data); } catch { return; }
    if (m.type === 'relay') { relay = m.relay || relay; return; }
    if (m.type === 'welcome') {
      const before = JSON.stringify([you, !!relay]);
      you = m.you || '';
      relay = m.relay || null;
      if (JSON.stringify([you, !!relay]) !== before) for (const t of tiles.values()) if (t.pc && t.agent.online && netPlan(t.agent).wan !== t.wan) t.connect();
      canControl = !!m.control;
      if (!canControl) setControl(false);
      quality = m.quality || {};
      qualityPcs = m.qualityPcs || {};
      renderQualBtn();
      for (const t of tiles.values()) t.renderInfo();
      renderFocus(); renderSelect(); return;
    }
    if (m.type === 'quality') { onQuality(m); return; }
    if (m.type === 'agents') { agents = m.agents || []; reconcile(); return; }
    for (const t of tiles.values()) if (t.session === m.session) { t.onSignal(m); break; }
  };
  ws.onclose = (e) => {
    if (expired) return;
    if (e.code === 4401) { showExpired(); return; } // ticket expired or revoked
    $('count').textContent = '与服务器断开，重连中…';
    // Running video keeps going: it never passed through the server.
    wsFails++;
    setTimeout(connectWS, Math.min(2000 * wsFails, 10000));
  };
}
function send(m) { if (ws && ws.readyState === 1) { ws.send(JSON.stringify(m)); return true; } return false; }

function showExpired() {
  expired = true;
  for (const t of tiles.values()) t.close();
  $('count').textContent = '链接已失效';
  const e = $('empty');
  e.hidden = false;
  e.querySelector('.empty-title').textContent = '访问链接已失效';
  e.querySelector('.empty-sub').textContent = '请回到控制台的「FlyLan 远控」页面重新打开。';
  wallEl.hidden = true;
}

// ---------- tiles ----------

class Tile {
  constructor(agent) {
    this.agent = agent;
    this.want = 'low';
    this.state = '';
    this.el = document.createElement('div');
    this.el.className = 'tile';
    // A card: the picture on top (查看 / 控制 on hover), name and state below.
    this.el.innerHTML = '<div class="screen"><video muted autoplay playsinline></video><div class="state-badge" hidden></div><div class="msg"></div><div class="stat"></div>' +
      '<div class="hover"><button class="btn" data-a="view">查看</button><button class="btn primary" data-a="ctl">控制</button></div></div>' +
      '<div class="info"><span class="dot"></span><span class="name"></span><span class="meta"></span></div>';
    this.video = this.el.querySelector('video');
    this.inView = true;
    this.paused = false;
    this.el._tile = this;
    if (viewObs) viewObs.observe(this.el);
    this.badgeEl = this.el.querySelector('.state-badge');
    this.msgEl = this.el.querySelector('.msg');
    this.statEl = this.el.querySelector('.stat');
    this.metaEl = this.el.querySelector('.meta');
    this.ctlBtn = this.el.querySelector('[data-a="ctl"]');
    this.el.querySelector('.name').textContent = displayName(agent);
    this.el.title = displayName(agent);
    this.el.addEventListener('click', (e) => {
      if (e.target.closest('.forget')) return;
      if (selectMode) { toggleSelect(this); return; }
      if (!this.agent.online) return;
      const wantCtl = !!e.target.closest('[data-a="ctl"]');
      openFocus(this, wantCtl);
    });
    this.stats = {};
    this.prev = null;
    this.agentStat = null;
    this.stuck = 0;
    this.slow = 0;
  }

  update(agent) {
    const wasOnline = this.agent.online;
    this.agent = agent;
    this.el.querySelector('.name').textContent = displayName(agent);
    this.el.title = displayName(agent);
    if (!agent.online) { this.close(); this.setState('offline'); }
    else if (!wasOnline || !this.pc) this.connect();
    this.renderInfo();
  }

  // The strip under the picture: state, encoder, last seen.
  renderInfo() {
    const a = this.agent;
    let html = '';
    if (this.state === 'offline') {
      html = a.lastSeen ? '离线 · ' + fmtAgo(new Date(a.lastSeen)) : '离线';
    } else if (this.state === 'connecting' || this.state === 'retry') {
      html = this.state === 'retry' ? '重连中…' : '连接中…';
    } else if (this.state === 'live') {
      const enc = encoderLabel(a.encoder);
      if (enc) html = '<span class="chip' + (enc.cpu ? ' warn' : '') + '" title="' + esc(enc.title) + '">' + esc(enc.text) + '</span>';
      const p = pathLabel(this);
      if (p) html = '<span class="chip' + (p.relay ? ' relay' : ' wan') + '" title="' + esc(p.title) + '">' + esc(p.text) + '</span>' + html;
    }
    if (this.why && this.state !== 'offline') html = '<span class="chip warn" title="' + esc(this.why) + '">外网看不了</span>' + html;
    const own = qSummary(a.id);
    if (own) html = '<span class="chip q" title="' + esc('这台单独设了画质：' + own) + '">单独画质</span>' + html;
    this.metaEl.innerHTML = html;
    this.ctlBtn.hidden = !(canControl && a.control);
    const st = a.online && a.state && a.state.label ? a.state : null;
    if (st) {
      const tone = stateTone(st.tone);
      this.badgeEl.className = 'state-badge tone-' + tone;
      this.badgeEl.innerHTML = '<i class="state-dot"></i>' + esc(st.label);
      this.badgeEl.title = stateTooltip(st);
      this.badgeEl.hidden = false;
    } else {
      this.badgeEl.hidden = true;
    }
    if (focusTile === this) renderFocus();
  }

  setState(s, text) {
    this.state = s;
    this.el.classList.remove('live', 'connecting', 'retry', 'offline');
    this.el.classList.add(s);
    if (s === 'offline') {
      const seen = this.agent.lastSeen ? new Date(this.agent.lastSeen) : null;
      this.msgEl.innerHTML = OFFLINE_ICON + '<div' + (seen ? ' title="最后在线 ' + fmtTime(seen) + '"' : '') + '>离线</div>' +
        '<button class="forget" title="从列表移除，电脑重新连上后会再出现">移除</button>';
      this.msgEl.querySelector('.forget').onclick = () => send({ type: 'forget', agent: this.agent.id });
    } else {
      this.msgEl.textContent = text || (s === 'connecting' ? '连接中…' : s === 'retry' ? '连接断开，重连中…' : '');
    }
    this.renderInfo();
    if (s === 'live' && pendingCtl === this && focusTile === this) { pendingCtl = null; setControl(true); }
    if (focusTile === this) renderFocus();
  }

  async connect() {
    this.close();
    if (!this.agent.online) { this.setState('offline'); return; }
    this.setState('connecting');
    const session = 's' + (++sessionSeq);
    this.session = session;
    const plan = netPlan(this.agent);
    this.wan = plan.wan;
    this.why = plan.why || '';
    this.path = '';
    this.connected = false;
    const conf = { iceServers: [], bundlePolicy: 'max-bundle' };
    if (this.wan) {
      // Direct first (STUN finds both public addresses), then the relay
      // over UDP, then over TCP; a PC stays on the step that worked.
      let step = this.wanStep || 0;
      if (step === 2 && !(relay.turnTcp && relay.turnTcp.urls)) step = 0;
      this.step = step;
      if (step === 0) conf.iceServers = [relay.stun];
      else { conf.iceServers = [step === 1 ? relay.turnUdp : relay.turnTcp]; conf.iceTransportPolicy = 'relay'; }
      if (step > 0) this.setState('connecting', '外网' + WAN_STEPS[step] + '连接中…');
    }
    const pc = new RTCPeerConnection(conf);
    this.pc = pc;
    const tr = pc.addTransceiver('video', { direction: 'recvonly' });
    this.receiver = tr.receiver;
    try {
      const caps = RTCRtpReceiver.getCapabilities('video').codecs;
      const h264 = caps.filter((c) => /h264/i.test(c.mimeType));
      if (h264.length) tr.setCodecPreferences(h264.concat(caps.filter((c) => !/h264/i.test(c.mimeType))));
    } catch {}
    this.lowLatency();
    const dc = pc.createDataChannel('ctl');
    this.dc = dc;
    dc.onopen = () => {
      if (this.dc !== dc) return;
      this.paused = this.shouldPause();
      try { dc.send(JSON.stringify({ q: this.paused ? 'off' : this.want })); } catch {}
      if (focusTile === this) renderFocus();
    };
    dc.onclose = () => {
      if (this.dc !== dc) return;
      if (focusTile === this) renderFocus();
      if (this.pc === pc && this.agent.online && pc.connectionState !== 'closed') this.retry('控制通道断开');
    };
    dc.onerror = () => {
      if (this.dc !== dc) return;
      if (focusTile === this) renderFocus();
    };
    this.cursor = '';
    dc.onmessage = (e) => {
      let s; try { s = JSON.parse(e.data); } catch { return; }
      if (s.t === 'stat') { this.agentStat = s; if (focusTile === this) renderFocus(); }
      else if (s.t === 'cur') this.setCursor(s);
      else if (s.t === 'clip' && focusTile === this && controlling && typeof s.text === 'string') copyLocal(s.text);
      else if (s.t === 'err' && focusTile === this && controlling) flash('操作未生效：' + String(s.text || ''), true);
    };
    pc.ontrack = (e) => {
      if (e.receiver) this.receiver = e.receiver;
      this.lowLatency();
      this.stream = new MediaStream([e.track]);
      this.video.srcObject = this.stream;
      if (focusTile === this) {
        $('fVideo').srcObject = this.stream;
        $('fVideo').play().catch(() => {});
      }
    };
    pc.onconnectionstatechange = () => {
      if (this.pc !== pc) return;
      const st = pc.connectionState;
      if (st === 'connected') { clearTimeout(this.timer); this.connected = true; if (this.wan) this.wanStep = this.step; this.setState('live'); }
      else if (st === 'failed') this.retry('连接失败');
      else if (st === 'disconnected') {
        clearTimeout(this.timer);
        this.timer = setTimeout(() => { if (this.pc === pc && pc.connectionState !== 'connected') this.retry('连接断开'); }, 4000);
      }
    };
    try {
      await pc.setLocalDescription(await pc.createOffer());
      await iceGathered(pc, this.wan ? 3000 : 1500);
      if (this.pc !== pc) return;
      const offer = { type: 'offer', agent: this.agent.id, session, sdp: pc.localDescription.sdp };
      if (this.wan) offer.mode = 'wan';
      if (!send(offer)) { this.retry('服务器未连接'); return; }
      // Outside, a direct try that goes nowhere moves on to the relay sooner.
      const wait = this.wan && this.step === 0 ? 8000 : 12000;
      this.timer = setTimeout(() => { if (this.pc === pc && pc.connectionState !== 'connected') this.retry('连接超时'); }, wait);
    } catch (err) {
      this.retry(String(err && err.message || err));
    }
  }

  async onSignal(m) {
    if (m.type === 'answer' && this.pc) {
      try { await this.pc.setRemoteDescription({ type: 'answer', sdp: m.sdp }); }
      catch (err) { this.retry('应答无效'); }
    } else if (m.type === 'error' || m.type === 'close') {
      if (this.agent.online) this.retry(m.error || '对方关闭了连接');
    }
  }

  retry(reason) {
    const wan = this.wan, never = !this.connected, step = this.step || 0;
    this.close();
    if (!this.agent.online) { this.setState('offline'); return; }
    if (wan && never) {
      // This way did not work from here: try the next one at once.
      const next = (step + 1) % WAN_STEPS.length;
      this.wanStep = next;
      if (next !== 0) {
        this.setState('retry', '外网' + WAN_STEPS[step] + '不通，改用' + WAN_STEPS[next] + '…');
        this.retryTimer = setTimeout(() => this.connect(), 300);
        return;
      }
      reason = relay ? '外网直连和中转都没连上（中心的中转端口可能没在安全组放行）' : reason;
    }
    this.setState('retry', reason + '，重连中…');
    this.retryTimer = setTimeout(() => this.connect(), 2000);
  }

  close() {
    clearTimeout(this.timer);
    clearTimeout(this.retryTimer);
    const oldPc = this.pc;
    const oldSession = this.session;
    this.pc = null; this.dc = null; this.receiver = null; this.session = null; this.prev = null; this.agentStat = null; this.stuck = 0; this.cursor = '';
    this.paused = false;
    this.el.classList.remove('paused');
    this.video.srcObject = null;
    if (oldPc) {
      if (oldSession) send({ type: 'close', session: oldSession });
      try { oldPc.close(); } catch {}
    }
  }

  // The PC's pointer shape, drawn by the browser while controlling: it
  // moves with the local mouse at once instead of with the video.
  setCursor(c) {
    if (c.png) cursorCSS.set(c.k, 'url(data:image/png;base64,' + c.png + ') ' + (c.x || 0) + ' ' + (c.y || 0) + ', default');
    // A pointer the PC reports hidden (no mouse plugged in, "hide while
    // typing", touch mode) or could not read still gets an arrow here: the
    // picture has no pointer while controlling, so hiding it loses the mouse.
    this.cursor = (c.k && cursorCSS.get(c.k)) || 'default';
    if (focusTile === this) applyCursor();
  }

  lowLatency() {
    if (!this.receiver) return;
    try { this.receiver.jitterBufferTarget = 0; } catch {}
    try { this.receiver.playoutDelayHint = 0; } catch {}
  }

  setQuality(q) {
    this.want = q;
    const wasPaused = this.paused;
    this.paused = this.shouldPause();
    if (wasPaused !== this.paused) {
      this.stuck = 0; this.prev = null;
      this.el.classList.toggle('paused', this.paused);
      if (!this.paused) this.lowLatency();
    }
    if (this.dc && this.dc.readyState === 'open') this.dc.send(JSON.stringify({ q: this.paused ? 'off' : q }));
  }

  // Pictures nobody sees are paused (0.11.0): the tab is hidden, another PC
  // is enlarged over the wall, or the card is scrolled out of view. The PC
  // then stops encoding for this page; the last frame stays on the card.
  shouldPause() {
    if (!this.agent.online || !versionAtLeast(this.agent.version, '0.11.0')) return false;
    if (document.hidden) return true;
    if (focusTile) return focusTile !== this;
    return !this.inView;
  }
  applyPause() {
    const want = this.shouldPause();
    if (want === this.paused) return;
    this.paused = want;
    this.stuck = 0; this.prev = null;
    this.el.classList.toggle('paused', want);
    if (!want) this.lowLatency();
    if (this.dc && this.dc.readyState === 'open') this.dc.send(JSON.stringify({ q: want ? 'off' : this.want }));
  }

  async sample() {
    if (!this.pc || this.state !== 'live') return;
    if (this.paused) { this.stuck = 0; this.prev = null; return; } // no frames on purpose
    let rep;
    try { rep = await this.pc.getStats(); } catch { return; }
    let inb = null, tr = null;
    const byId = new Map();
    rep.forEach((r) => {
      byId.set(r.id, r);
      if (r.type === 'inbound-rtp' && r.kind === 'video') inb = r;
      if (r.type === 'transport') tr = r;
    });
    if (this.wan) {
      const pair = tr && byId.get(tr.selectedCandidatePairId);
      const lc = pair && byId.get(pair.localCandidateId), rc = pair && byId.get(pair.remoteCandidateId);
      const path = !lc ? '' : (lc.candidateType === 'relay' || (rc && rc.candidateType === 'relay')) ? 'relay' : 'direct';
      if (path !== this.path) { this.path = path; this.renderInfo(); }
      if (prefs.net === 'auto' && lc && rc && lc.candidateType === 'host' && rc.candidateType === 'host' && isPrivateIP(rc.address) && !lanSeen.has(this.agent.id)) {
        lanSeen.add(this.agent.id); // same LAN after all: full quality
        this.connect();
        return;
      }
    }
    if (!inb) return;
    const now = performance.now();
    const p = this.prev;
    if (p) {
      const dt = (now - p.t) / 1000;
      const frames = (inb.framesDecoded || 0) - p.frames;
      const em = (inb.jitterBufferEmittedCount || 0) - p.em;
      this.stats = {
        fps: frames / dt,
        kbps: ((inb.bytesReceived || 0) - p.bytes) * 8 / 1000 / dt,
        w: inb.frameWidth || 0, h: inb.frameHeight || 0,
        jb: em > 0 ? ((inb.jitterBufferDelay || 0) - p.jb) / em * 1000 : 0,
        dec: inb.decoderImplementation || '',
        lost: inb.packetsLost || 0,
      };
      // A live screen always sends frames (capture runs at a fixed rate),
      // so several seconds without one means the stream is stuck.
      this.stuck = frames > 0 ? 0 : this.stuck + 1;
      if (this.stuck >= 6) { this.retry('画面卡住'); return; }
      // Outside: a picture that keeps piling up in the buffer means the
      // network cannot carry it; the agent steps down on this note.
      if (this.wan && this.stats.jb > 250) {
        if (++this.slow >= 3 && this.dc && this.dc.readyState === 'open') { this.slow = 0; try { this.dc.send(JSON.stringify({ net: 'slow' })); } catch {} }
      } else this.slow = 0;
    }
    this.prev = { t: now, frames: inb.framesDecoded || 0, bytes: inb.bytesReceived || 0,
      jb: inb.jitterBufferDelay || 0, em: inb.jitterBufferEmittedCount || 0 };
    const s = this.stats;
    if (s.fps !== undefined) {
      this.statEl.textContent = Math.round(s.fps) + ' fps · ' + fmtRate(s.kbps);
      this.statEl.classList.toggle('slow', s.fps < 15);
    }
    if (focusTile === this) renderFocus();
  }
}

function iceGathered(pc, ms) {
  if (pc.iceGatheringState === 'complete') return Promise.resolve();
  return new Promise((resolve) => {
    const t = setTimeout(resolve, ms);
    pc.addEventListener('icegatheringstatechange', () => {
      if (pc.iceGatheringState === 'complete') { clearTimeout(t); resolve(); }
    });
  });
}

// schedulePauses: a picture that is wanted again resumes at once (or after a
// short resumeDelay when closing focus, so quickly picking another PC does not
// wake every other tile on the wall). Focusing one PC pauses all other tiles
// immediately; scrolling or tab switches still debounce pausing by 2 s.
let pauseTimer = 0;
let resumeTimer = 0;
function schedulePauses(opts) {
  const immediatePause = !!(opts && opts.immediatePause);
  const resumeDelay = (opts && opts.resumeDelay) || 0;
  clearTimeout(pauseTimer);
  clearTimeout(resumeTimer);
  const doResume = () => {
    for (const t of tiles.values()) if (t.paused && !t.shouldPause()) t.applyPause();
  };
  if (resumeDelay > 0) resumeTimer = setTimeout(doResume, resumeDelay);
  else doResume();
  if (immediatePause) {
    for (const t of tiles.values()) if (!t.paused && t.shouldPause()) t.applyPause();
  } else {
    pauseTimer = setTimeout(() => { for (const t of tiles.values()) t.applyPause(); }, 2000);
  }
}
const viewObs = typeof IntersectionObserver === 'function' ? new IntersectionObserver((entries) => {
  for (const e of entries) { const t = e.target._tile; if (t) t.inView = e.isIntersecting; }
  schedulePauses();
}, { root: wallEl, threshold: 0 }) : null;
document.addEventListener('visibilitychange', schedulePauses);

// #pc=<id>[&ctl=1] (0.12.0): the console's 查看/控制 buttons open the wall
// with that PC enlarged. Waits up to a minute for it to come online, then
// drops the parameter from the hash.
let wantPc = (() => {
  const h = new URLSearchParams(location.hash.slice(1));
  return h.get('pc') ? { id: h.get('pc'), ctl: h.get('ctl') === '1', until: Date.now() + 60000 } : null;
})();
function openWanted() {
  if (!wantPc) return;
  const t = tiles.get(wantPc.id);
  const late = Date.now() > wantPc.until;
  if (!late && !(t && t.agent.online)) return;
  const w = wantPc;
  wantPc = null;
  savePrefs(); // rewrites the hash without pc/ctl
  if (late || selectMode) return;
  openFocus(t, w.ctl);
}

function reconcile() {
  const seen = new Set();
  for (const a of agents) {
    seen.add(a.id);
    let t = tiles.get(a.id);
    if (!t) { t = new Tile(a); tiles.set(a.id, t); t.update(Object.assign({}, a, { online: false })); t.update(a); }
    else t.update(a);
  }
  for (const [id, t] of tiles) if (!seen.has(id)) { t.close(); t.el.remove(); tiles.delete(id); if (focusTile === t) closeFocus(); }
  render();
  renderSelect();
  schedulePauses();
  openWanted();
}

function stateTone(t) {
  return ['good', 'info', 'warn', 'bad', 'muted'].includes(t) ? t : 'muted';
}
function stateTooltip(st) {
  const parts = ['状态：' + st.label];
  if (st.rule) parts.push('规则：' + st.rule);
  if (st.detail) parts.push(st.detail);
  if (typeof st.confidence === 'number' && st.confidence > 0) parts.push('置信度 ' + Math.round(st.confidence * 100) + '%');
  if (st.since) parts.push('开始于 ' + fmtAgo(new Date(st.since)));
  return parts.join('\n');
}
function renderStateBar() {
  const bar = $('stateBar');
  const online = agents.filter((a) => a.online);
  const counts = new Map(); // label -> { count, tone }
  let unlabelled = 0;
  for (const a of online) {
    if (a.state && a.state.label) {
      const cur = counts.get(a.state.label);
      if (cur) cur.count++;
      else counts.set(a.state.label, { count: 1, tone: stateTone(a.state.tone) });
    } else {
      unlabelled++;
    }
  }
  if (!counts.size) {
    if (stateFilter) stateFilter = '';
    bar.hidden = true;
    bar.innerHTML = '';
    return;
  }
  if (stateFilter && stateFilter !== '__none__' && !counts.has(stateFilter)) stateFilter = '';
  if (stateFilter === '__none__' && !unlabelled) stateFilter = '';
  const items = [...counts.entries()].sort((a, b) => b[1].count - a[1].count || a[0].localeCompare(b[0], 'zh-CN'));
  let html = '<button type="button" class="state-pill' + (!stateFilter ? ' on' : '') + '" data-sf="">全部状态 <b>' + online.length + '</b></button>';
  for (const [label, info] of items) {
    html += '<button type="button" class="state-pill tone-' + info.tone + (stateFilter === label ? ' on' : '') + '" data-sf="' + esc(label) + '"><i class="state-dot"></i>' + esc(label) + ' <b>' + info.count + '</b></button>';
  }
  if (unlabelled) {
    html += '<button type="button" class="state-pill tone-muted' + (stateFilter === '__none__' ? ' on' : '') + '" data-sf="__none__"><i class="state-dot"></i>未识别 <b>' + unlabelled + '</b></button>';
  }
  bar.innerHTML = html;
  bar.hidden = false;
}
$('stateBar').addEventListener('click', (e) => {
  const b = e.target.closest('[data-sf]');
  if (!b) return;
  const v = b.dataset.sf;
  stateFilter = stateFilter === v ? '' : v;
  render();
  schedulePauses();
});

function visibleTiles() {
  return agents.map((a) => tiles.get(a.id)).filter((t) => {
    if (!t) return false;
    if (prefs.onlyOnline && !t.agent.online) return false;
    if (stateFilter) {
      if (!t.agent.online) return false;
      const lbl = t.agent.state && t.agent.state.label ? t.agent.state.label : '';
      if (stateFilter === '__none__') return !lbl;
      return lbl === stateFilter;
    }
    return true;
  });
}

function render() {
  renderStateBar();
  const list = visibleTiles();
  // Keep DOM order equal to the agent order without re-creating videos.
  const want = new Set(list.map((t) => t.el));
  for (const el of [...wallEl.children]) if (!want.has(el)) el.remove();
  list.forEach((t, i) => { if (wallEl.children[i] !== t.el) wallEl.insertBefore(t.el, wallEl.children[i] || null); });
  const online = agents.filter((a) => a.online).length;
  $('count').innerHTML = '在线 <b>' + online + '</b> / ' + agents.length;
  if (!expired) $('empty').hidden = agents.length > 0;
  layout();
}

// Pick the column count that makes tiles as large as possible while the
// whole wall fits on screen.
// A card is its 16:9 picture plus the info strip and borders.
const CARD_EXTRA = 43;
function layout() {
  const n = wallEl.children.length;
  const gap = 14;
  const W = wallEl.clientWidth - gap * 2, H = wallEl.clientHeight - gap * 2;
  if (!n || W <= 0) return;
  let cols, tw;
  if (prefs.cols === 'auto') {
    let best = 0, bestC = 1;
    for (let c = 1; c <= n; c++) {
      const r = Math.ceil(n / c);
      const w = Math.min((W - gap * (c - 1)) / c, ((H - gap * (r - 1)) / r - CARD_EXTRA) * 16 / 9 + 2);
      if (w > best) { best = w; bestC = c; }
    }
    cols = bestC; tw = Math.floor(best);
  } else {
    cols = Number(prefs.cols);
    tw = Math.floor((W - gap * (cols - 1)) / cols);
  }
  wallEl.style.gridTemplateColumns = 'repeat(' + cols + ', ' + tw + 'px)';
}

// ---------- focus view ----------

let pendingCtl = null; // 控制 pressed on a card: take control once it is live

function openFocus(t, wantCtl) {
  pendingCtl = null;
  if (focusTile && focusTile !== t) setControl(false, { keepQuality: true });
  const old = focusTile;
  focusTile = t;
  if (old && old !== t) old.setQuality('low'); // paused now: it is behind the enlarged PC
  const takeCtl = !!(wantCtl && canControl && t.agent.control);
  if (takeCtl && t.state === 'live') {
    // Request ctl directly without spinning up an intermediate high encoder.
    setControl(true);
  } else {
    t.setQuality('high');
    if (takeCtl) pendingCtl = t;
  }
  schedulePauses({ immediatePause: true });
  $('fVideo').srcObject = t.stream || null;
  $('fVideo').play().catch(() => {});
  $('focus').hidden = false;
  renderFocus();
}

function closeFocus() {
  pendingCtl = null;
  setCC(false);
  setControl(false, { keepQuality: true });
  if (focusTile) focusTile.setQuality('low');
  focusTile = null;
  // Delay waking paused wall thumbnails briefly so quickly switching to
  // another PC does not wake every other machine on the wall.
  schedulePauses({ resumeDelay: 250 });
  $('fVideo').srcObject = null;
  $('focus').hidden = true;
  if (document.fullscreenElement === $('focus')) document.exitFullscreen().catch(() => {});
}

function stepFocus(d) {
  const list = visibleTiles().filter((t) => t.agent.online);
  if (!focusTile || list.length < 2) return;
  const i = list.indexOf(focusTile);
  openFocus(list[(i + d + list.length) % list.length]);
}

function renderFocus() {
  const t = focusTile;
  if (!t) return;
  $('fName').textContent = displayName(t.agent);
  const fBadge = $('fBadge');
  const st = t.agent.online && t.agent.state && t.agent.state.label ? t.agent.state : null;
  if (st) {
    fBadge.className = 'fbar-badge tone-' + stateTone(st.tone);
    fBadge.innerHTML = '<i class="state-dot"></i>' + esc(st.label);
    fBadge.title = stateTooltip(st);
    fBadge.hidden = false;
  } else {
    fBadge.hidden = true;
  }
  $('fDot').className = 'fbar-dot' + (t.state === 'live' ? ' live' : t.state === 'offline' ? '' : ' wait');
  const lockedNow = document.pointerLockElement === $('fStage');
  const readyNow = ctlReady(t);
  $('fState').textContent = controlling ? (!readyNow ? '控制通道连接中…' : lockedNow ? '控制中 · 鼠标已锁定' : '控制中') : t.state === 'live' ? '观看中' : t.state === 'offline' ? '已离线' : '连接中…';
  $('fState').classList.toggle('on', controlling && readyNow);
  const hd = t.agentStat && (t.agentStat.q === 'high' || t.agentStat.q === 'ctl');
  $('fQuality').textContent = hd ? '高清' : '切换高清…';
  $('fQuality').classList.toggle('hd', hd);
  const s = t.stats || {};
  const a = t.agentStat || {};
  const sum = [];
  if (s.w) sum.push(s.w + '×' + s.h);
  if (s.fps !== undefined) sum.push(Math.round(s.fps) + ' fps');
  if (s.kbps !== undefined) sum.push(fmtRate(s.kbps));
  $('fSummary').textContent = sum.join(' · ') || '等待画面…';
  const rows = [];
  const pl = pathLabel(t);
  rows.push(['线路', pl ? pl.long : '局域网直连']);
  if (a.wan && a.kbps) rows.push(['码率上限', fmtRate(a.kbps)]);
  if (t.why) rows.push(['外网', t.why]);
  if (s.jb) rows.push(['缓冲', Math.round(s.jb) + ' ms']);
  if (a.enc) rows.push(['编码', a.enc]);
  if (typeof a.lag === 'number' && t.state === 'live') rows.push(['编码排队', a.lag + ' ms']);
  if (a.src) rows.push(['采集', sourceLabel(a.src, a.enc)]);
  if (s.dec) rows.push(['解码', s.dec]);
  if (s.lost) rows.push(['丢包', String(s.lost)]);
  if (t.agent.version) rows.push(['被控端版本', t.agent.version]);
  if (t.agent.mode) rows.push(['运行方式', t.agent.mode === 'service' ? '系统服务（开机就在线，锁屏也能控制）' : '登录后启动（锁屏和登录界面看不到）']);
  $('fStats').innerHTML = rows.map(([k, v]) => '<dt>' + esc(k) + '</dt><dd>' + esc(v) + '</dd>').join('');
  const down = $('fDown');
  down.hidden = !(hd && (a.down || a.ndown));
  if (a.ndown) {
    down.textContent = '网速不够，已自动降到 ' + (a.mw ? a.mw + ' 宽 · ' : '') + a.mfps + ' 帧';
    down.title = '外网线路跟不上这个清晰度（丢包或画面积压），被控端自动降低了；网好了会慢慢调回去';
  } else if (a.down) {
    down.textContent = '已自动降到 ' + (a.mw ? a.mw + ' 宽 · ' : '') + a.mfps + ' 帧';
    down.title = '这台电脑没有能用的显卡编码，CPU 编码跟不上原来的清晰度和帧率，为了不卡顿、不延迟，被控端自动降低了；过几分钟会再试着调回去';
  }
  const ctl = $('fCtl');
  ctl.hidden = !canControl;
  const able = canControl && !!t.agent.control && t.state === 'live';
  ctl.disabled = !able && !controlling;
  ctl.title = !t.agent.control ? '这台电脑的被控端不支持控制（版本太旧，或在这台电脑上关掉了）' : '用这台电脑的键盘鼠标';
  ctl.textContent = controlling ? '结束控制' : '控制';
  ctl.classList.toggle('primary', !controlling);
  $('fLock').hidden = !controlling;
  $('fLock').classList.toggle('on', lockedNow);
  $('fLock').querySelector('span').textContent = lockedNow ? '解锁鼠标' : '锁定鼠标';
  $('fFull').querySelector('span').textContent = document.fullscreenElement ? '退出全屏' : '全屏';
  // Win+L and Ctrl+Alt+Del never reach the page (the viewer's own Windows
  // takes them), so the agent does them on request (0.6.1+).
  const keysOK = controlling && versionAtLeast(t.agent.version, '0.6.1');
  $('fLockPC').hidden = !keysOK;
  $('fSAS').hidden = !(keysOK && t.agent.mode === 'service');
  $('fSendFiles').hidden = $('fSendDir').hidden = !canFiles(t);
  $('fQual').hidden = !canControl;
  $('fKeys').hidden = !controlling;
  $('fHint').hidden = !controlling;
  $('fHint').classList.toggle('warn', controlling && !readyNow);
  $('fHint').textContent = !readyNow
    ? '控制通道未就绪（正在重连），暂时无法点击或发送快捷键'
    : lockedNow ? '鼠标已锁定在画面里，按 Esc 解锁' : '控制中：键盘鼠标都发给这台电脑';
  applyCursor();
  const msg = t.state === 'live' ? '' : t.state === 'offline' ? '已离线' : (t.msgEl.textContent || '连接中…');
  $('fMsg').hidden = !msg;
  $('fMsg').textContent = msg;
}

function toggleFullscreen(el) {
  if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
  else el.requestFullscreen().catch(() => flash('浏览器未允许进入全屏', true));
}

// ---------- remote control ----------
// Input goes over the tile's data channel straight to the agent, which
// honours it only when the server marked this page's link as allowed.

const cursorCSS = new Map(); // cursor key → CSS cursor value

function applyCursor() {
  const t = focusTile;
  // Old agents (0.3.0) draw the pointer into the video: keep a plain cursor.
  const own = t && t.agentStat && t.agentStat.q === 'ctl';
  stage.style.cursor = controlling && own ? (t.cursor || 'default') : (controlling ? 'crosshair' : '');
}

const ctlReady = (t) => !!(t && t.dc && t.dc.readyState === 'open');
let notReadyAt = 0;
function warnNotReady() {
  const now = Date.now();
  if (now - notReadyAt < 2500) return;
  notReadyAt = now;
  flash('控制通道未就绪，正在重连，请稍后再试', true);
}

function sendInput(m) {
  if (m.i === 'x' && altHeld) releaseAlt(); // the agent lets go of everything; keep Alt+Tab in step
  const t = focusTile;
  if (!controlling || !ctlReady(t)) return false;
  try { t.dc.send(JSON.stringify(m)); return true; } catch { return false; }
}

function setControl(on, opts) {
  if (on && !(focusTile && canControl && focusTile.agent.control)) return;
  if (!on && controlling) {
    sendInput({ i: 'x' }); // let go of anything still held
    if (document.pointerLockElement) document.exitPointerLock();
    try { navigator.keyboard && navigator.keyboard.unlock(); } catch {}
  }
  controlling = on;
  // While controlling, watch the picture without the pointer and draw the
  // pointer here; back to the normal high quality afterwards.
  if (focusTile && !(opts && opts.keepQuality)) focusTile.setQuality(on ? 'ctl' : 'high');
  $('focus').classList.toggle('controlling', on);
  applyCursor();
  if (on) { $('fStage').focus(); lockKeys(); }
  tuck(on);
  renderFocus();
}

// While controlling, the floating bar slides up out of the way after a
// moment; moving the mouse to the top edge (or onto it) brings it back.
let tuckTimer = 0;
function tuck(on) {
  clearTimeout(tuckTimer);
  $('focus').classList.remove('tucked');
  if (on && controlling) tuckTimer = setTimeout(() => {
    if (controlling && $('cc').hidden && !$('fBar').matches(':hover')) $('focus').classList.add('tucked');
  }, 2500);
}
$('fCatch').addEventListener('mouseenter', () => tuck(false));
$('fBar').addEventListener('mouseenter', () => tuck(false));
$('fBar').addEventListener('mouseleave', () => tuck(true));

// 控制中心
function setCC(open) {
  $('cc').hidden = !open;
  $('ccBtn').classList.toggle('on', open);
  if (open) { clearTimeout(tuckTimer); $('focus').classList.remove('tucked'); renderFocus(); }
  else tuck(true);
}
$('ccBtn').onclick = (e) => { e.currentTarget.blur(); setCC($('cc').hidden); };

// While controlling in full screen, also take keys like Esc and Win.
function lockKeys() {
  if (!controlling || !document.fullscreenElement) return;
  try { navigator.keyboard && navigator.keyboard.lock().catch(() => {}); } catch {}
}

// Picture coordinates (0..1) of a mouse event; the video is letterboxed.
function videoPoint(e, v) {
  v = v || $('fVideo');
  const vw = v.videoWidth, vh = v.videoHeight;
  if (!vw || !vh) return null;
  const r = v.getBoundingClientRect();
  const s = Math.min(r.width / vw, r.height / vh);
  const w = vw * s, h = vh * s;
  const x = (e.clientX - r.left - (r.width - w) / 2) / w;
  const y = (e.clientY - r.top - (r.height - h) / 2) / h;
  if (x < 0 || x > 1 || y < 0 || y > 1) return null;
  return { x: Math.round(x * 10000) / 10000, y: Math.round(y * 10000) / 10000 };
}

// Every move goes out at once: browsers already fire mousemove once per
// frame, and holding it back another frame is what made it feel sluggish.
const locked = () => document.pointerLockElement === $('fStage');

const stage = $('fStage');
// pointerrawupdate (Chrome, secure pages) reports every mouse report, not
// just one per frame: smoother aiming in games under pointer lock.
const rawMoves = 'onpointerrawupdate' in window;
function relMove(e) {
  const dx = Math.round(e.movementX), dy = Math.round(e.movementY);
  if (dx || dy) sendInput({ i: 'r', dx, dy });
}
if (rawMoves) stage.addEventListener('pointerrawupdate', (e) => { if (controlling && locked()) relMove(e); });
stage.addEventListener('mousemove', (e) => {
  if (!controlling) return;
  if (locked()) { if (!rawMoves) relMove(e); return; }
  const p = videoPoint(e);
  if (p) { lastPoint = p; sendInput({ i: 'm', x: p.x, y: p.y }); }
});
stage.addEventListener('mousedown', (e) => {
  if (!$('cc').hidden) setCC(false);
  if (!controlling) return;
  e.preventDefault();
  stage.focus();
  if (!ctlReady(focusTile)) { warnNotReady(); return; }
  if (!locked()) { const p = videoPoint(e); if (!p) return; sendInput({ i: 'm', x: p.x, y: p.y }); }
  sendInput({ i: 'b', b: e.button, d: true });
});
document.addEventListener('mouseup', (e) => {
  if (!controlling) return;
  sendInput({ i: 'b', b: e.button, d: false });
});
stage.addEventListener('wheel', (e) => {
  if (!controlling) return;
  e.preventDefault();
  const k = e.deltaMode === 1 ? 40 : e.deltaMode === 2 ? 120 : 1.2; // ≈120 per notch
  const dx = Math.round(-e.deltaX * k), dy = Math.round(-e.deltaY * k);
  if (dx || dy) sendInput({ i: 'w', dx, dy });
}, { passive: false });
stage.addEventListener('contextmenu', (e) => { if (controlling) e.preventDefault(); });
stage.addEventListener('auxclick', (e) => { if (controlling) e.preventDefault(); });

function onKey(e, down) {
  if (!controlling || !e.code) return false;
  if (e.target.closest && e.target.closest('input, textarea, select, .dlg-mask')) return false;
  if (down && e.code === 'KeyV' && e.ctrlKey && !e.altKey && clipOK(focusTile)) {
    // Ctrl+V: let the browser fire 'paste' (no preventDefault) and send our
    // clipboard first; the V follows from the paste handler.
    e.stopImmediatePropagation();
    if (e.repeat) { e.preventDefault(); return true; }
    clearTimeout(pasteWait);
    pasteWait = setTimeout(() => { pasteWait = 0; pressV(); }, 300); // nothing pasteable: plain Ctrl+V
    return true;
  }
  e.preventDefault();
  e.stopImmediatePropagation();
  sendInput({ i: 'k', c: e.code, d: down });
  return true;
}
document.addEventListener('keydown', (e) => onKey(e, true), true);

// Clipboard (0.6.2). Your copy → Ctrl+V in the picture pastes it on the PC
// (files are sent to the folder under the pointer, like a drop). A copy on
// the PC → your clipboard.
let pasteWait = 0, lastPoint = null, pendingCopy = null;
const clipOK = (t) => !!t && versionAtLeast(t.agent.version, '0.6.2');
function pressV() {
  sendInput({ i: 'k', c: 'KeyV', d: true });
  sendInput({ i: 'k', c: 'KeyV', d: false });
}
document.addEventListener('paste', (e) => {
  if (!controlling || !pasteWait) return;
  if (e.target.closest && e.target.closest('input, textarea')) return;
  e.preventDefault();
  clearTimeout(pasteWait);
  pasteWait = 0;
  const cd = e.clipboardData;
  const files = cd && cd.files ? [...cd.files] : [];
  if (files.length && canFiles(focusTile)) {
    sendInput({ i: 'x' }); // let go of Ctrl
    const dest = lastPoint ? { mode: 'point', x: lastPoint.x, y: lastPoint.y } : { mode: 'desktop' };
    sendTo([focusTile], files.map((f) => ({ file: f, rel: f.name })), dest);
    return;
  }
  const text = cd ? cd.getData('text/plain') : '';
  if (text) {
    if (new TextEncoder().encode(text).length > 200 * 1024) flash('复制的文字太长（超过 200 KB），没有粘贴过去', true);
    else sendInput({ i: 'clip', text });
  }
  pressV();
}, true);
function copyByCommand(text) {
  const ta = document.createElement('textarea');
  ta.value = text;
  ta.setAttribute('readonly', '');
  ta.style.cssText = 'position:fixed;left:-9999px;top:0;opacity:0';
  (document.fullscreenElement || document.body).appendChild(ta);
  const prev = document.activeElement;
  ta.select();
  let ok = false;
  try { ok = document.execCommand('copy'); } catch {}
  ta.remove();
  try { (prev && prev !== document.body ? prev : stage).focus({ preventScroll: true }); } catch {}
  return ok;
}
function copyLocal(text) {
  const done = () => { pendingCopy = null; flash('已复制到你的电脑'); };
  // Without a click or key just before, the browser refuses: then on the next one.
  const later = () => { pendingCopy = text; };
  if (window.isSecureContext && navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(text).then(done, () => (copyByCommand(text) ? done() : later()));
  } else if (copyByCommand(text)) done();
  else later();
}
function flushCopy() {
  if (pendingCopy === null || !controlling) return;
  const text = pendingCopy;
  pendingCopy = null;
  if (copyByCommand(text)) flash('已复制到你的电脑');
}
window.addEventListener('pointerdown', flushCopy, true); // window: before onKey stops the event
window.addEventListener('keyup', flushCopy, true);
let flashTimer = 0;
function flash(msg, bad) {
  const el = $('toast');
  el.textContent = msg;
  el.classList.toggle('bad', !!bad);
  el.hidden = false;
  clearTimeout(flashTimer);
  flashTimer = setTimeout(() => { el.hidden = true; }, bad ? 4000 : 1800);
}
document.addEventListener('keyup', (e) => onKey(e, false), true);
window.addEventListener('blur', () => sendInput({ i: 'x' }));
document.addEventListener('visibilitychange', () => { if (document.hidden) sendInput({ i: 'x' }); });
document.addEventListener('pointerlockchange', () => { if (!locked()) sendInput({ i: 'x' }); renderFocus(); });
document.addEventListener('pointerlockerror', () => { if (controlling) flash('浏览器未允许锁定鼠标，请先点一下画面再试', true); });
document.addEventListener('fullscreenchange', lockKeys);
document.addEventListener('fullscreenchange', renderFocus);
// Only the fullscreen element is drawn in fullscreen: the drop hint, the
// transfer list and the dialogs move into it and back.
document.addEventListener('fullscreenchange', () => {
  const host = document.fullscreenElement || document.body;
  for (const id of ['dropHint', 'sendDlg', 'dirDlg', 'qualDlg', 'xfers', 'toast']) host.appendChild($(id));
});

// ---------- file drop ----------
// Files go over their own data channel ("file") straight to the agent,
// which only takes them from pages allowed to control the PC. One PC: the
// drop point picks the folder (desktop or the Explorer window there).
// Several selected PCs: a dialog picks the desktop or a typed folder.

let selectMode = false;
const selected = new Set(); // agent ids
const canFiles = (t) => canControl && t && t.agent.online && t.agent.files && t.pc && t.state === 'live';

function toggleSelect(t) {
  if (!t.agent.online) return;
  if (selected.has(t.agent.id)) selected.delete(t.agent.id); else selected.add(t.agent.id);
  renderSelect();
}
function renderSelect() {
  for (const id of [...selected]) { const t = tiles.get(id); if (!t || !t.agent.online) selected.delete(id); }
  document.body.classList.toggle('selecting', selectMode);
  for (const t of tiles.values()) t.el.classList.toggle('picked', selected.has(t.agent.id));
  $('selMode').hidden = !canControl;
  $('selMode').classList.toggle('on', selectMode);
  $('selBar').hidden = !selectMode;
  $('selCount').textContent = selected.size ? '已选 ' + selected.size + ' 台，把文件拖到页面上即可群发' : '点画面选择电脑';
}
$('selMode').onclick = () => { selectMode = !selectMode; if (!selectMode) selected.clear(); renderSelect(); };
$('selAll').onclick = () => { for (const t of visibleTiles()) if (t.agent.online) selected.add(t.agent.id); renderSelect(); };
$('selNone').onclick = () => { selected.clear(); renderSelect(); };

// Reads a drop into { items: [{file, rel}], folders: [names not read] },
// walking dropped folders. Must be called inside the drop event: the
// browser empties the DataTransfer once the event is over.
async function collectDrop(dt) {
  const plain = [...(dt.files || [])];
  const entries = [];
  for (const it of dt.items || []) {
    const en = it.kind === 'file' && it.webkitGetAsEntry ? it.webkitGetAsEntry() : null;
    if (en) entries.push(en);
  }
  if (!entries.length) return { items: plain.map((f) => ({ file: f, rel: f.name })), folders: [] };
  try {
    return { items: await walkEntries(entries), folders: [] };
  } catch (err) {
    // Opened from the console (/p/fly.lan/) the page is a sandbox with
    // an opaque origin, where Chrome refuses the entries API (EncodingError).
    // Plain files still come through dataTransfer.files; folders have to be
    // picked again with a folder input (pickFolders).
    const files = new Set(entries.filter((en) => en.isFile).map((en) => en.name));
    return {
      items: plain.filter((f) => files.has(f.name)).map((f) => ({ file: f, rel: f.name })),
      folders: entries.filter((en) => en.isDirectory).map((en) => en.name),
    };
  }
}

async function walkEntries(entries) {
  const out = [];
  const fileOf = (en) => new Promise((res, rej) => en.file(res, rej));
  const readAll = async (dir) => {
    const r = dir.createReader(), all = [];
    for (;;) {
      const batch = await new Promise((res, rej) => r.readEntries(res, rej));
      if (!batch.length) return all;
      all.push(...batch);
    }
  };
  const walk = async (en) => {
    if (en.isFile) out.push({ file: await fileOf(en), rel: en.fullPath.replace(/^\/+/, '') });
    else if (en.isDirectory) for (const c of await readAll(en)) await walk(c);
  };
  for (const en of entries) await walk(en);
  return out;
}

// Asks for dropped folders again through a folder picker, which works in
// the sandbox. Resolves to the picked files ([] = skip them) or null.
function pickFolders(folders, others) {
  return new Promise((resolve) => {
    const picked = [];
    const input = document.createElement('input');
    input.type = 'file';
    input.webkitdirectory = true;
    input.multiple = true;
    input.onchange = () => {
      for (const f of input.files) picked.push({ file: f, rel: f.webkitRelativePath || f.name });
      input.value = '';
      paint();
    };
    const paint = () => {
      const tops = [...new Set(picked.map((x) => x.rel.split('/')[0]))];
      $('dirWhat').textContent = '拖进来的文件夹「' + folders.join('」「') + '」浏览器不让这个页面直接读取。点「选择文件夹」，在弹出的窗口里选中' +
        (folders.length > 1 ? '它们（一次选一个）' : '它') + '，浏览器问「上传」时点上传（只是发给那台电脑，不会传到网上）。';
      $('dirPicked').textContent = picked.length ? '已选：' + tops.join('、') + '（' + picked.length + ' 个文件）' : '';
      $('dirOthers').textContent = others.length ? '另外拖进来的 ' + others.length + ' 个文件会一起发送。' : '';
      $('dirPick').textContent = picked.length && tops.length < folders.length ? '再选一个文件夹' : '选择文件夹';
      $('dirOk').disabled = !picked.length && !others.length;
      $('dirOk').textContent = picked.length ? '发送' : others.length ? '只发文件' : '发送';
    };
    const done = (v) => { $('dirDlg').hidden = true; $('dirOk').onclick = $('dirCancel').onclick = $('dirPick').onclick = null; resolve(v); };
    $('dirPick').onclick = () => input.click();
    $('dirCancel').onclick = () => done(null);
    $('dirOk').onclick = () => done(picked);
    paint();
    $('dirDlg').hidden = false;
  });
}

const CHUNK = 64 * 1024;

// One transfer to one PC. dest: {mode:'point',x,y} | {mode:'desktop'} | {mode:'path',path}.
function sendFiles(t, items, dest, row) {
  return new Promise((resolve, reject) => {
    if (!canFiles(t)) { reject(new Error(t.agent.files ? '没连上' : '被控端版本太旧')); return; }
    const total = items.reduce((n, x) => n + x.file.size, 0);
    const dc = t.pc.createDataChannel('file', { ordered: true });
    dc.binaryType = 'arraybuffer';
    dc.bufferedAmountLowThreshold = 1 << 20;
    let sent = 0, saved = 0, finished = false, waitDir = null, lastPath = '';
    const fail = (msg) => { if (finished) return; finished = true; try { dc.close(); } catch {} reject(new Error(msg)); };
    const progress = () => row.progress(total ? Math.max(0, sent - dc.bufferedAmount) / total : 1);
    const timer = setInterval(progress, 300);
    dc.onmessage = (e) => {
      let m; try { m = JSON.parse(e.data); } catch { return; }
      if (m.t === 'dir') { row.dir(m.path, m.note); if (waitDir) waitDir(); }
      else if (m.t === 'saved') { saved++; lastPath = m.path; }
      else if (m.t === 'err') fail(m.msg || '对方出错');
      else if (m.t === 'done') {
        finished = true; clearInterval(timer); row.progress(1);
        try { dc.close(); } catch {}
        resolve({ saved, lastPath });
      }
    };
    dc.onclose = () => { clearInterval(timer); fail('连接断开'); };
    const drain = () => new Promise((res) => {
      if (dc.bufferedAmount < 4 << 20) { res(); return; }
      dc.onbufferedamountlow = () => { dc.onbufferedamountlow = null; res(); };
    });
    dc.onopen = async () => {
      try {
        const dirKnown = new Promise((res) => { waitDir = res; });
        dc.send(JSON.stringify(Object.assign({ t: 'batch' }, dest)));
        await dirKnown;
        for (const it of items) {
          if (finished) return;
          dc.send(JSON.stringify({ t: 'file', name: it.rel, size: it.file.size }));
          for (let off = 0; off < it.file.size; off += CHUNK) {
            if (finished) return;
            const buf = await it.file.slice(off, off + CHUNK).arrayBuffer();
            await drain();
            dc.send(buf);
            sent += buf.byteLength;
          }
          dc.send(JSON.stringify({ t: 'end' }));
        }
        dc.send(JSON.stringify({ t: 'done' }));
      } catch (err) { fail(String(err && err.message || err)); }
    };
  });
}

// ---- transfer panel ----
function xferRow(name, what) {
  const el = document.createElement('div');
  el.className = 'xfer';
  el.innerHTML = '<div class="xfer-top"><b></b><span class="xfer-st">等待中</span></div><div class="xfer-what"></div><div class="xfer-bar"><i></i></div>';
  el.querySelector('b').textContent = name;
  el.querySelector('.xfer-what').textContent = what;
  $('xferList').prepend(el);
  $('xfers').hidden = false;
  const st = el.querySelector('.xfer-st');
  return {
    progress(f) { el.querySelector('i').style.width = Math.round(f * 100) + '%'; if (!el.classList.contains('done') && !el.classList.contains('bad')) st.textContent = Math.round(f * 100) + '%'; },
    dir(path, note) { el.querySelector('.xfer-what').textContent = what + ' → ' + path + (note ? '（' + note + '）' : ''); },
    ok(text) { el.classList.add('done'); st.textContent = text || '已保存'; },
    bad(text) { el.classList.add('bad'); st.textContent = '失败'; el.querySelector('.xfer-what').textContent = text; },
  };
}
$('xferClose').onclick = () => { $('xfers').hidden = true; $('xferList').innerHTML = ''; };

function fmtSize(n) {
  if (n >= 1 << 30) return (n / (1 << 30)).toFixed(1) + ' GB';
  if (n >= 1 << 20) return (n / (1 << 20)).toFixed(1) + ' MB';
  if (n >= 1024) return Math.round(n / 1024) + ' KB';
  return n + ' B';
}
function describe(items) {
  const size = fmtSize(items.reduce((n, x) => n + x.file.size, 0));
  const tops = new Set(items.map((x) => x.rel.split('/')[0]));
  return (tops.size === 1 ? [...tops][0] : tops.size + ' 项') + (items.length > 1 ? '（' + items.length + ' 个文件，' + size + '）' : '（' + size + '）');
}

async function sendTo(targets, items, dest) {
  const what = describe(items);
  const jobs = targets.map((t) => ({ t, row: xferRow(displayName(t.agent), what) }));
  let i = 0;
  const worker = async () => {
    while (i < jobs.length) {
      const j = jobs[i++];
      try { await sendFiles(j.t, items, dest, j.row); j.row.ok('已保存'); }
      catch (err) { j.row.bad(String(err && err.message || err)); }
    }
  };
  await Promise.all(Array.from({ length: Math.min(4, jobs.length) }, worker));
}

// ---- send dialog (several PCs) ----
function askDest(n, items) {
  return new Promise((resolve) => {
    $('sendWhat').textContent = '把 ' + describe(items) + ' 发给 ' + n + ' 台电脑';
    const path = $('sendPath');
    path.value = prefs.destPath || '';
    $('sendDesk').checked = !prefs.destPath;
    $('sendDir').checked = !!prefs.destPath;
    $('sendErr').textContent = '';
    $('sendDlg').hidden = false;
    const done = (v) => { $('sendDlg').hidden = true; $('sendOk').onclick = $('sendCancel').onclick = null; resolve(v); };
    path.oninput = () => { $('sendDir').checked = true; };
    $('sendCancel').onclick = () => done(null);
    $('sendOk').onclick = () => {
      if ($('sendDesk').checked) { prefs.destPath = ''; savePrefs(); done({ mode: 'desktop' }); return; }
      const p = path.value.trim().replace(/^"|"$/g, '');
      if (!/^[a-zA-Z]:[\\/]/.test(p) && !/^\\\\/.test(p)) { $('sendErr').textContent = '要写完整路径，例如 D:\\游戏\\配置'; return; }
      prefs.destPath = p; savePrefs(); done({ mode: 'path', path: p });
    };
  });
}

// ---- drag and drop ----
let dragDepth = 0;
const hasFiles = (e) => e.dataTransfer && [...(e.dataTransfer.types || [])].includes('Files');
function dropInfo(e) {
  if (focusTile) {
    if (!canFiles(focusTile)) return { text: canControl ? '这台电脑的被控端不支持传文件（版本太旧）' : '这个链接只能看，不能传文件', ok: false };
    return { text: '松手发送到「' + displayName(focusTile.agent) + '」：松手处是桌面就放桌面，是打开的文件夹窗口就放进那个文件夹', ok: true };
  }
  if (!canControl) return { text: '这个链接只能看，不能传文件。请从控制台「打开远程控制」', ok: false };
  if (selected.size) return { text: '松手发送给已选的 ' + selected.size + ' 台电脑', ok: true };
  const el = document.elementFromPoint(e.clientX, e.clientY);
  const tileEl = el && el.closest('.tile');
  const t = tileEl && [...tiles.values()].find((x) => x.el === tileEl);
  if (!t) return { text: '拖到某台电脑的画面上松手（或先「选择」几台再拖）', ok: false };
  if (!canFiles(t)) return { text: '「' + displayName(t.agent) + '」' + (t.agent.online ? '的被控端不支持传文件（版本太旧）' : '离线'), ok: false };
  return { text: '松手发送到「' + displayName(t.agent) + '」画面上松手的位置', ok: true, tile: t };
}
function showDrop(e) {
  const info = dropInfo(e);
  $('dropHint').hidden = false;
  $('dropHint').textContent = info.text;
  $('dropHint').classList.toggle('bad', !info.ok);
  for (const t of tiles.values()) t.el.classList.toggle('drop-target', info.tile === t);
}
function hideDrop() {
  dragDepth = 0;
  $('dropHint').hidden = true;
  for (const t of tiles.values()) t.el.classList.remove('drop-target');
}
document.addEventListener('dragenter', (e) => { if (!hasFiles(e)) return; e.preventDefault(); dragDepth++; showDrop(e); });
document.addEventListener('dragover', (e) => { if (!hasFiles(e)) return; e.preventDefault(); e.dataTransfer.dropEffect = 'copy'; showDrop(e); });
document.addEventListener('dragleave', (e) => { if (!hasFiles(e)) return; if (--dragDepth <= 0) hideDrop(); });
document.addEventListener('drop', async (e) => {
  if (!hasFiles(e)) return;
  e.preventDefault();
  const info = dropInfo(e);
  hideDrop();
  if (!info.ok) return;
  let dest = null, targets = [];
  if (focusTile) {
    const p = videoPoint(e);
    dest = p ? { mode: 'point', x: p.x, y: p.y } : { mode: 'desktop' };
    targets = [focusTile];
  } else if (info.tile) {
    const p = videoPoint(e, info.tile.video);
    dest = p ? { mode: 'point', x: p.x, y: p.y } : { mode: 'desktop' };
    targets = [info.tile];
  }
  const got = await collectDrop(e.dataTransfer);
  let items = got.items;
  if (got.folders.length) {
    const picked = await pickFolders(got.folders, items);
    if (picked === null) return;
    items = items.concat(picked);
  }
  if (!items.length) return;
  if (!targets.length) {
    targets = [...selected].map((id) => tiles.get(id)).filter(Boolean);
    dest = await askDest(targets.length, items);
    if (!dest) return;
  }
  sendTo(targets, items, dest);
});

// ---------- 快捷键 ----------
// Key combinations the viewer's own Windows (or browser) keeps for itself:
// sent as plain key presses over the control channel, so every agent that
// can be controlled (0.3.0+) does them.
const COMBOS = [
  { label: '任务管理器', kbd: 'Ctrl+Shift+Esc', keys: ['ControlLeft', 'ShiftLeft', 'Escape'] },
  { label: '切换窗口', kbd: 'Alt+Tab', alt: true, title: '连点几下往后切，停一秒松开 Alt' },
  { label: '任务视图', kbd: 'Win+Tab', keys: ['MetaLeft', 'Tab'], title: '所有窗口平铺出来，用鼠标点要的那个' },
  { label: '开始菜单', kbd: 'Win', keys: ['MetaLeft'] },
  { label: '显示桌面', kbd: 'Win+D', keys: ['MetaLeft', 'KeyD'] },
  { label: '文件资源管理器', kbd: 'Win+E', keys: ['MetaLeft', 'KeyE'] },
  { label: '运行', kbd: 'Win+R', keys: ['MetaLeft', 'KeyR'] },
  { label: '关闭窗口', kbd: 'Alt+F4', keys: ['AltLeft', 'F4'] },
];
const KEY_GAP = 30; // ms between presses: some programs miss instant chords
const pause = (ms) => new Promise((r) => setTimeout(r, ms));
let comboBusy = false;
// Agents 0.13.0 and later take a shortcut in one go by virtual key (what
// Windows hotkeys listen to); older ones get the keys one by one.
const vkKeys = () => !!focusTile && versionAtLeast(focusTile.agent.version, '0.13.0');
async function sendCombo(keys, label) {
  if (comboBusy || !controlling) return;
  if (altHeld) releaseAlt();
  if (!ctlReady(focusTile)) { warnNotReady(); return; }
  if (vkKeys()) {
    if (!sendInput({ i: 'combo', keys })) { warnNotReady(); return; }
    if (label) flash('已发送「' + label + '」');
    return;
  }
  comboBusy = true;
  try {
    for (const c of keys) { if (!sendInput({ i: 'k', c, d: true })) { warnNotReady(); return; } await pause(KEY_GAP); }
    for (const c of keys.slice().reverse()) { sendInput({ i: 'k', c, d: false }); await pause(KEY_GAP); }
    if (label) flash('已发送「' + label + '」');
  } finally { comboBusy = false; }
}
// Alt+Tab: the first press holds Alt; each further press within a second
// moves one window on; a second without a press lets go of Alt (switch).
let altHeld = false, altTimer = 0;
const vkKey = (c, d) => (vkKeys() ? { i: 'k', c, d, vk: true } : { i: 'k', c, d });
async function altTab(btn) {
  if (!controlling) return;
  if (!ctlReady(focusTile)) { warnNotReady(); return; }
  clearTimeout(altTimer);
  if (!altHeld) {
    altHeld = true;
    if (!sendInput(vkKey('AltLeft', true))) { altHeld = false; warnNotReady(); return; }
    await pause(KEY_GAP);
  }
  sendInput(vkKey('Tab', true)); await pause(KEY_GAP);
  sendInput(vkKey('Tab', false));
  btn.classList.add('on');
  altTimer = setTimeout(() => releaseAlt(btn), 1000);
}
function releaseAlt(btn) {
  clearTimeout(altTimer);
  if (altHeld) sendInput(vkKey('AltLeft', false));
  altHeld = false;
  for (const b of document.querySelectorAll('.cc-key.on')) b.classList.remove('on');
}
for (const k of COMBOS) {
  const b = document.createElement('button');
  b.className = 'cc-key';
  b.type = 'button';
  b.title = (k.title ? k.title + '（' + k.kbd + '）' : '在这台电脑上按 ' + k.kbd);
  b.innerHTML = '<span>' + esc(k.label) + '</span><kbd>' + esc(k.kbd) + '</kbd>';
  b.onclick = (e) => { e.currentTarget.blur(); if (k.alt) altTab(b); else sendCombo(k.keys, k.label); };
  $('fKeyGrid').appendChild(b);
}

$('fLockPC').onclick = (e) => {
  e.currentTarget.blur();
  if (altHeld) releaseAlt();
  if (!sendInput({ i: 'lock' })) { warnNotReady(); return; }
  setCC(false);
  flash('已发送锁屏');
};
$('fSAS').onclick = (e) => {
  e.currentTarget.blur();
  if (altHeld) releaseAlt();
  if (!sendInput({ i: 'sas' })) { warnNotReady(); return; }
  setCC(false);
  flash('已发送 Ctrl+Alt+Del');
};

$('fCtl').onclick = (e) => { e.currentTarget.blur(); setControl(!controlling); };
$('fLock').onclick = (e) => {
  e.currentTarget.blur();
  if (locked()) { document.exitPointerLock(); return; }
  setCC(false);
  const fail = () => flash('浏览器未允许锁定鼠标，请先点一下画面再试', true);
  const fallback = () => {
    try {
      const p = stage.requestPointerLock();
      if (p && p.catch) p.catch(fail);
    } catch { fail(); }
  };
  try {
    const r = stage.requestPointerLock({ unadjustedMovement: true });
    if (r && r.catch) r.catch(fallback);
  } catch { fallback(); }
};

// 控制中心「发送文件 / 发送文件夹」: pick, then to the desktop.
function pickAndSend(dir) {
  const t = focusTile;
  if (!canFiles(t)) { flash('当前连接未就绪，暂时无法发送文件', true); return; }
  const input = document.createElement('input');
  input.type = 'file';
  input.multiple = true;
  input.style.cssText = 'position:fixed;left:-9999px;top:0;opacity:0';
  if (dir) input.webkitdirectory = true;
  const cleanup = () => { try { input.remove(); } catch {} };
  input.onchange = () => {
    const items = [...input.files].map((f) => ({ file: f, rel: (dir && f.webkitRelativePath) || f.name }));
    cleanup();
    if (items.length && focusTile === t) sendTo([t], items, { mode: 'desktop' });
  };
  input.oncancel = cleanup;
  (document.fullscreenElement || document.body).appendChild(input);
  input.click();
}
$('fSendFiles').onclick = () => pickAndSend(false);
$('fSendDir').onclick = () => pickAndSend(true);

// ---------- helpers ----------

const OFFLINE_ICON = '<svg viewBox="0 0 24 24" width="30" height="30" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="4" width="18" height="12" rx="2"/><path d="M8 20h8M12 16v4M3 3l18 18"/></svg>';

function esc(v) { return String(v).replace(/[&<>"']/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c])); }

function sourceLabel(src, enc) {
  if (src === 'dxgi_native') return '进程内 DXGI 零拷贝 (dxgi_native)';
  if (src === 'ddagrab_gpu') return /x264/.test(enc || '') ? 'DXGI 硬件缩放 (ddagrab_gpu)' : 'DXGI 显存零拷贝 (ddagrab_gpu)';
  if (src === 'ddagrab') return 'DXGI (ddagrab)';
  if (src === 'gdigrab') return 'GDI (gdigrab)';
  return src;
}

// The encoder in words: CPU encoding is what makes a PC lag behind.
function encoderLabel(enc) {
  if (!enc) return null;
  if (enc === 'native_nvenc') return { text: 'N 卡原生硬编', title: '进程内零拷贝 NVENC 硬件编码（支持热调码率与按需关键帧）' };
  if (enc === 'native_amf') return { text: 'A 卡原生硬编', title: '进程内零拷贝 AMF 硬件编码（支持热调码率与按需关键帧）' };
  if (enc === 'native_qsv') return { text: '核显原生硬编', title: '进程内零拷贝 QSV 硬件编码（支持热调码率与按需关键帧）' };
  if (enc === 'native_mf') return { text: '系统原生硬编', title: '进程内零拷贝 Media Foundation 硬件编码（支持热调码率与按需关键帧）' };
  if (/nvenc/.test(enc)) return { text: 'N 卡编码', title: enc };
  if (/amf/.test(enc)) return { text: 'A 卡编码', title: enc };
  if (/qsv/.test(enc)) return { text: '核显编码', title: enc };
  if (/_mf$/.test(enc)) return { text: '系统硬编', title: enc };
  if (/x264/.test(enc)) return { text: 'CPU 编码', title: '没有能用的显卡编码，用 CPU 编码（' + enc + '），跟不上时会自动降帧率/清晰度', cpu: true };
  return { text: enc, title: enc };
}

function fmtAgo(d) {
  const min = Math.floor((Date.now() - d.getTime()) / 60000);
  if (min < 1) return '刚刚';
  if (min < 60) return min + ' 分钟前';
  if (min < 24 * 60) return Math.floor(min / 60) + ' 小时前';
  if (min < 7 * 24 * 60) return Math.floor(min / 1440) + ' 天前';
  return fmtTime(d);
}

// pathLabel: how a tile's picture travels, for chips and the 控制中心.
function pathLabel(t) {
  if (!t.wan) return null;
  if (t.path === 'relay') return { relay: true, text: '中转', long: '外网中转（经过中心服务器，占中心带宽）', title: '外网中转：直连没打通，画面经过中心服务器转发' };
  if (t.path === 'direct') return { relay: false, text: '外网', long: '外网直连（打通了，不经过服务器）', title: '外网直连：不经过服务器' };
  return { relay: false, text: '外网', long: '外网', title: '外网' };
}
function fmtRate(kbps) { return kbps >= 1000 ? (kbps / 1000).toFixed(1) + ' Mbps' : Math.round(kbps) + ' kbps'; }
function fmtTime(d) {
  const p = (n) => String(n).padStart(2, '0');
  const today = new Date();
  const sameDay = d.toDateString() === today.toDateString();
  return (sameDay ? '' : (d.getMonth() + 1) + '-' + d.getDate() + ' ') + p(d.getHours()) + ':' + p(d.getMinutes());
}

// ---------- wiring ----------

function applyPrefs() {
  document.querySelectorAll('#cols button').forEach((b) => b.classList.toggle('on', b.dataset.cols === String(prefs.cols)));
  $('onlyOnline').checked = prefs.onlyOnline;
  $('showStats').checked = prefs.stats;
  document.querySelectorAll('#net button').forEach((b) => b.classList.toggle('on', b.dataset.net === prefs.net));
  document.body.classList.toggle('stats', prefs.stats);
}

$('cols').addEventListener('click', (e) => {
  const b = e.target.closest('button'); if (!b) return;
  prefs.cols = b.dataset.cols; savePrefs(); applyPrefs(); layout();
});
$('onlyOnline').onchange = (e) => { prefs.onlyOnline = e.target.checked; savePrefs(); render(); };
$('net').addEventListener('click', (e) => {
  const b = e.target.closest('button'); if (!b || b.dataset.net === prefs.net) return;
  prefs.net = b.dataset.net; savePrefs(); applyPrefs(); lanSeen.clear();
  for (const t of tiles.values()) { t.wanStep = 0; if (t.agent.online) t.connect(); }
});
$('showStats').onchange = (e) => { prefs.stats = e.target.checked; savePrefs(); applyPrefs(); };
$('fsWall').onclick = () => toggleFullscreen(document.documentElement);
$('fClose').onclick = closeFocus;
$('fPrev').onclick = () => stepFocus(-1);
$('fNext').onclick = () => stepFocus(1);
$('fFull').onclick = () => toggleFullscreen($('focus'));
$('fStage').ondblclick = () => { if (!controlling) toggleFullscreen($('focus')); };
document.addEventListener('keydown', (e) => {
  if (!$('qualDlg').hidden) { if (e.key === 'Escape') closeQuality(); return; }
  if (e.target.closest && e.target.closest('input, select')) return;
  if (focusTile) {
    if (e.key === 'Escape' && !$('cc').hidden) setCC(false);
    else if (e.key === 'Escape' && !document.fullscreenElement) closeFocus();
    else if (e.key === 'ArrowLeft') stepFocus(-1);
    else if (e.key === 'ArrowRight') stepFocus(1);
    else if (e.key === 'f' || e.key === 'F') toggleFullscreen($('focus'));
  } else if (e.key === 'f' || e.key === 'F') toggleFullscreen(document.documentElement);
});
new ResizeObserver(layout).observe(wallEl);
setInterval(() => { for (const t of tiles.values()) t.sample(); }, 1000);
setInterval(() => { for (const t of tiles.values()) if (t.state === 'offline') t.renderInfo(); }, 30000);

// ---------- 画质设置 ----------
// Four pictures: on the LAN and from outside, each as a wall tile and
// enlarged (controlling uses the enlarged one). Control links may change
// them; the center hands them to every PC at once.

const Q_DEFAULT = {
  low: { w: 960, fps: 30, kbps: 2000 }, high: { w: 1920, fps: 60, kbps: 8000 },
  wanLow: { w: 640, fps: 15, kbps: 400 }, wanHigh: { w: 1920, fps: 30, kbps: 4000 },
};
const Q_ROWS = [
  { sec: '局域网', note: '和电脑在同一个局域网' },
  { key: 'low', label: '多屏小画面' },
  { key: 'high', label: '点开大画面', sub: '远程控制也用它' },
  { sec: '外网', note: '跨网访问，经过中心或直连，省流量' },
  { key: 'wanLow', label: '多屏小画面' },
  { key: 'wanHigh', label: '点开大画面', sub: '远程控制也用它' },
];
const Q_WIDTHS = [[640, '360p'], [960, '540p'], [1280, '720p'], [1600, '900p'], [1920, '1080p'], [2560, '2K'], [3840, '4K']];
const Q_FPS = [5, 10, 15, 20, 24, 30, 45, 60];
const Q_KBPS = [200, 300, 400, 500, 800, 1000, 1500, 2000, 3000, 4000, 5000, 6000, 8000, 10000, 12000, 15000, 20000, 30000];
const mbps = (k) => (k >= 1000 ? +(k / 1000).toFixed(1) : +(k / 1000).toFixed(2)) + ' Mbps';
const Q_FIELDS = [
  { f: 'w', head: '清晰度', list: Q_WIDTHS.map(([v, l]) => [v, l]), fmt: (v) => { const x = Q_WIDTHS.find((w) => w[0] === v); return x ? x[1] : v + ' 宽'; } },
  { f: 'fps', head: '帧率', list: Q_FPS.map((v) => [v, v + ' 帧']), fmt: (v) => v + ' 帧' },
  { f: 'kbps', head: '码率', list: Q_KBPS.map((v) => [v, mbps(v)]), fmt: mbps },
];
let qSaving = false;
let qTarget = ''; // '' = all PCs, else an agent id

function renderQualBtn() { $('qualBtn').hidden = !canControl; }
// qAll is the setting for all PCs; qFor what one PC runs (its own fields on top).
function qAll(key) { return Object.assign({}, Q_DEFAULT[key], quality[key] || {}); }
function qOwn(id, key) { return ((qualityPcs[id] || {})[key]) || {}; }
function qFor(id, key) {
  const out = qAll(key), own = qOwn(id, key);
  for (const f of ['w', 'fps', 'kbps']) if (own[f]) out[f] = own[f];
  return out;
}
// qSummary describes a PC's own settings, '' when it has none.
function qSummary(id) {
  const parts = [];
  for (const r of Q_ROWS) {
    if (!r.key) continue;
    const own = qOwn(id, r.key), set = Q_FIELDS.filter((f) => own[f.f]).map((f) => f.fmt(own[f.f]));
    if (set.length) parts.push((r.key.startsWith('wan') ? '外网' : '局域网') + r.label + ' ' + set.join(' · '));
  }
  return parts.join('；');
}

function openQuality(id) {
  if (!canControl) return;
  qTarget = id && agents.some((a) => a.id === id) ? id : '';
  const ts = $('qTarget');
  ts.innerHTML = '';
  const opt = (v, l) => { const o = document.createElement('option'); o.value = v; o.textContent = l; ts.appendChild(o); };
  opt('', '所有电脑');
  for (const a of agents) opt(a.id, displayName(a) + (qSummary(a.id) ? ' · 单独设置' : '') + (a.online ? '' : '（离线）'));
  ts.value = qTarget;
  $('qErr').textContent = '';
  $('qOk').disabled = false;
  qSaving = false;
  buildQuality();
  $('qualDlg').hidden = false;
  (qTarget ? $('qGrid').querySelector('select') : ts).focus();
}

function buildQuality() {
  const pc = qTarget;
  $('qTarget').classList.toggle('pc', !!pc);
  const a = agents.find((x) => x.id === pc);
  $('qSub').textContent = pc
    ? '只改「' + (a ? displayName(a) : pc) + '」。选「跟随全部」的项和所有电脑一样，以后改所有电脑时也跟着变。'
    : '对所有电脑生效，保存后马上切换（正在看的画面会停顿一下）。单独设过的电脑，单独设的那几项不变。';
  $('qReset').textContent = pc ? '全部跟随' : '恢复默认';
  $('qReset').title = pc ? '这台电脑不再单独设置，全部和所有电脑一样' : '四项都回到默认值';
  const g = $('qGrid');
  g.innerHTML = '';
  const cell = (cls, html) => { const d = document.createElement('div'); d.className = cls; d.innerHTML = html; g.appendChild(d); return d; };
  cell('q-head q-head-blank', '');
  for (const f of Q_FIELDS) cell('q-head', f.head);
  for (const r of Q_ROWS) {
    if (r.sec) { cell('q-sec', r.sec + ' <small>' + r.note + '</small>'); continue; }
    cell('q-label', r.label + (r.sub ? '<small>' + r.sub + '</small>' : ''));
    const all = qAll(r.key), def = Q_DEFAULT[r.key], own = pc ? qOwn(pc, r.key) : null;
    for (const f of Q_FIELDS) {
      const sel = document.createElement('select');
      sel.dataset.key = r.key; sel.dataset.f = f.f;
      sel.setAttribute('aria-label', (r.key.startsWith('wan') ? '外网' : '局域网') + r.label + f.head);
      const cur = pc ? (own[f.f] || 0) : all[f.f];
      const vals = f.list.slice();
      if (cur && !vals.some((v) => v[0] === cur)) vals.push([cur, f.fmt(cur)]);
      vals.sort((x, y) => x[0] - y[0]);
      if (pc) vals.unshift([0, '跟随全部 · ' + f.fmt(all[f.f])]);
      for (const [v, l] of vals) {
        const o = document.createElement('option');
        o.value = v; o.textContent = l + (!pc && v === def[f.f] ? ' · 默认' : '');
        sel.appendChild(o);
      }
      sel.value = cur;
      sel.onchange = qChanged;
      g.appendChild(sel);
    }
  }
  qChanged();
}
function closeQuality() { $('qualDlg').hidden = true; qSaving = false; }

// qForm reads the dialog: per key, the chosen fields (0 = follow all PCs).
function qForm() {
  const out = {};
  for (const k of Object.keys(Q_DEFAULT)) out[k] = {};
  for (const sel of $('qGrid').querySelectorAll('select')) out[sel.dataset.key][sel.dataset.f] = +sel.value;
  return out;
}
function qChanged() {
  const form = qForm(), pc = qTarget;
  for (const sel of $('qGrid').querySelectorAll('select')) {
    const v = +sel.value;
    sel.classList.toggle('changed', pc ? v !== 0 : v !== Q_DEFAULT[sel.dataset.key][sel.dataset.f]);
    sel.classList.toggle('follow', !!pc && v === 0);
  }
  // What watching costs with these settings, so a choice can be judged.
  const eff = (id, key) => {
    if (pc) { const o = qFor(pc, key); for (const f of ['w', 'fps', 'kbps']) if (form[key][f]) o[f] = form[key][f]; return id === pc ? o : qFor(id, key); }
    const o = Object.assign({}, form[key]), own = qOwn(id, key);
    for (const f of ['w', 'fps', 'kbps']) if (own[f]) o[f] = own[f];
    return o;
  };
  let note = '';
  if (pc) {
    note = '这台：局域网多屏约 <b>' + mbps(eff(pc, 'low').kbps) + '</b>，点开 ' + mbps(eff(pc, 'high').kbps) +
      '；外网多屏约 <b>' + mbps(eff(pc, 'wanLow').kbps) + '</b>，点开 ' + mbps(eff(pc, 'wanHigh').kbps) + '。';
  } else {
    const on = agents.filter((a) => a.online);
    const list = on.length ? on : [{ id: '' }];
    const lan = list.reduce((n, a) => n + eff(a.id, 'low').kbps, 0), wan = list.reduce((n, a) => n + eff(a.id, 'wanLow').kbps, 0);
    const warn = wan > 5000 ? ' <span class="warn">超过中转默认限速 5 Mbps，经过中转时会自动降低</span>' : '';
    const own = agents.filter((a) => qSummary(a.id)).length;
    note = '按 <b>' + list.length + '</b> 台在线电脑算：局域网多屏总带宽约 <b>' + mbps(lan) + '</b>，外网约 <b>' + mbps(wan) +
      '</b>，点开一台另加最多 ' + mbps(form.wanHigh.kbps) + '。' + warn + (own ? '<br>有 ' + own + ' 台电脑单独设了画质（卡片上标「单独画质」）。' : '');
  }
  $('qEst').innerHTML = note;
  const old = agents.filter((a) => a.online && (!pc || a.id === pc) && !versionAtLeast(a.version, '0.8.0')).length;
  $('qOld').textContent = old ? (pc ? '这台电脑的被控端还没更新到 0.8.0，更新后才按这里的设置。' : '有 ' + old + ' 台电脑的被控端还没更新到 0.8.0，更新后才按这里的设置。') : '';
}
function saveQuality() {
  const form = qForm(), q = {};
  for (const k of Object.keys(form)) {
    const v = form[k];
    if (qTarget) {
      // Only the fields set for this PC; an empty object drops its settings.
      const own = {};
      for (const f of ['w', 'fps', 'kbps']) if (v[f]) own[f] = v[f];
      if (Object.keys(own).length) q[k] = own;
    } else {
      // Entries equal to the default stay out: the PC keeps its own default.
      const d = Q_DEFAULT[k];
      if (v.w !== d.w || v.fps !== d.fps || v.kbps !== d.kbps) q[k] = v;
    }
  }
  $('qErr').textContent = '';
  const m = { type: 'quality', quality: q };
  if (qTarget) m.agent = qTarget;
  if (!send(m)) { $('qErr').textContent = '和服务器断开了，等重连后再保存'; return; }
  qSaving = true;
  $('qOk').disabled = true;
  setTimeout(() => { if (qSaving) { qSaving = false; $('qOk').disabled = false; $('qErr').textContent = '服务器没有回应，请再试一次'; } }, 8000);
}
function onQuality(m) {
  if (m.error) {
    if (qSaving && !$('qualDlg').hidden) { $('qErr').textContent = m.error; qSaving = false; $('qOk').disabled = false; } else flash(m.error, true);
    return;
  }
  quality = m.quality || {};
  qualityPcs = m.qualityPcs || {};
  for (const t of tiles.values()) t.renderInfo();
  if (qSaving) {
    qSaving = false; $('qOk').disabled = false; closeQuality();
    const a = agents.find((x) => x.id === qTarget);
    flash(qTarget ? '画质已保存，「' + (a ? displayName(a) : qTarget) + '」马上切换' : '画质已保存，所有电脑马上切换');
  }
}
$('qualBtn').onclick = () => openQuality('');
$('fQual').onclick = () => { if (focusTile) { setCC(false); openQuality(focusTile.agent.id); } };
$('qTarget').onchange = (e) => { qTarget = e.target.value; $('qErr').textContent = ''; buildQuality(); };
$('qCancel').onclick = closeQuality;
$('qOk').onclick = saveQuality;
$('qReset').onclick = () => {
  for (const sel of $('qGrid').querySelectorAll('select')) sel.value = qTarget ? 0 : Q_DEFAULT[sel.dataset.key][sel.dataset.f];
  qChanged();
};
$('qualDlg').addEventListener('pointerdown', (e) => { if (e.target === $('qualDlg')) closeQuality(); });

applyPrefs();
connectWS();

// versionAtLeast("0.6.1-pre.1", "0.6.1") is true; unknown versions are not.
function versionAtLeast(v, want) {
  const p = (x) => String(x || '').split('-')[0].split('.').map((n) => parseInt(n, 10));
  const a = p(v), b = p(want);
  if (a.length < 3 || a.some(isNaN)) return false;
  for (let i = 0; i < 3; i++) if (a[i] !== b[i]) return a[i] > b[i];
  return true;
}

