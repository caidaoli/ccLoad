const t = window.t;

let currentLogsPage = 1;
let logsPageSize = 15;
let totalLogsPages = 1;
let totalLogs = 0;
let currentLogsCustomTimeRange = null;
let authTokens = []; // 令牌列表
let logsChannelNameCombobox = null; // 渠道名筛选组合框
let logsModelCombobox = null; // 模型筛选组合框
let logsStatusCombobox = null; // 状态码筛选组合框
window.logsChannels = []; // 渠道列表（来自 /dashboard/models）
window.availableLogsModels = []; // 可用模型列表
window.availableLogsStatusCodes = []; // 可用状态码列表
let logsExactChannelNameValue = '';
let logsExactModelValue = '';
let logsDefaultTestContent = 'sonnet 4.0的发布日期是什么'; // 默认测试内容（从设置加载）
let logChannelClickAction = 'edit'; // 日志页渠道名点击行为：edit|navigate

function firstConfiguredLogsTestContent(value) {
  const firstContent = window.TestContent?.firstPipeSeparatedTestContent;
  if (typeof firstContent === 'function') return firstContent(value, logsDefaultTestContent);
  return String(value ?? '')
    .split('|')
    .map((content) => content.trim())
    .find(Boolean) || logsDefaultTestContent;
}

let latestActiveRequests = []; // 缓存 ui.js 最近一次推送的活动请求，供 load() 即时刷新
let lastActiveRequestStates = null; // Map<id, fingerprint>：上次活跃请求状态，用于检测请求结束/渠道切换
let logsLoadInFlight = false;
let logsLoadPending = false;
// logsLoadScheduled 已被 _scheduleLoadTimer 取代

// === 列显隐 ===
const LOGS_COL_STORAGE_KEY = 'ccload_logs_columns';

const LOG_COLUMNS = [
  { key: 'time',        cls: 'logs-col-time',        i18n: 'logs.colTime' },
  { key: 'ip',          cls: 'logs-col-ip',          i18n: 'logs.colIP' },
  { key: 'tokenDesc',   cls: 'logs-col-token-desc',  i18n: 'logs.colTokenDesc' },
  { key: 'apiKey',      cls: 'logs-col-api-key',     i18n: 'logs.colApiKey' },
  { key: 'channel',     cls: 'logs-col-channel',     i18n: 'logs.colChannel' },
  { key: 'model',       cls: 'logs-col-model',       i18n: 'common.model' },
  { key: 'status',      cls: 'logs-col-status',      i18n: 'logs.statusCode' },
  { key: 'timing',      cls: 'logs-col-timing',      i18n: 'logs.colTiming' },
  { key: 'speed',       cls: 'logs-col-speed',       i18n: 'logs.colSpeed' },
  { key: 'input',       cls: 'logs-col-input',       i18n: 'logs.colInput' },
  { key: 'output',      cls: 'logs-col-output',      i18n: 'logs.colOutput' },
  { key: 'cacheRead',   cls: 'logs-col-cache-read',  i18n: 'logs.colCacheRead' },
  { key: 'cacheWrite',  cls: 'logs-col-cache-write', i18n: 'logs.colCacheWrite' },
  { key: 'cacheUtil',   cls: 'logs-col-cache-util',  i18n: 'logs.colCacheUtil' },
  { key: 'cost',        cls: 'logs-col-cost',        i18n: 'logs.colCost' },
  { key: 'message',     cls: 'logs-col-message',     i18n: 'logs.colMessage' },
];

// 窄桌面放不下全部列，这些列默认隐藏；列设置里的显式选择优先
const LOGS_NARROW_HIDDEN_COLUMNS = new Set(['ip', 'tokenDesc']);
const logsNarrowDesktopQuery = window.matchMedia?.('(min-width: 769px) and (max-width: 1439px)');

let colVisibility = {};
let colStyleEl = null;

function loadColVisibility() {
  try {
    const saved = localStorage.getItem(LOGS_COL_STORAGE_KEY);
    if (saved) {
      colVisibility = JSON.parse(saved);
      return;
    }
  } catch (_) { /* ignore */ }
  colVisibility = {};
}

function saveColVisibility() {
  const toSave = {};
  for (const col of LOG_COLUMNS) {
    if (typeof colVisibility[col.key] === 'boolean') toSave[col.key] = colVisibility[col.key];
  }
  if (Object.keys(toSave).length === 0) {
    localStorage.removeItem(LOGS_COL_STORAGE_KEY);
  } else {
    localStorage.setItem(LOGS_COL_STORAGE_KEY, JSON.stringify(toSave));
  }
}

function defaultColVisible(key) {
  return !(logsNarrowDesktopQuery?.matches && LOGS_NARROW_HIDDEN_COLUMNS.has(key));
}

function isColVisible(key) {
  return colVisibility[key] ?? defaultColVisible(key);
}

function applyColVisibility() {
  if (!colStyleEl) {
    colStyleEl = document.createElement('style');
    colStyleEl.id = 'logs-col-visibility';
    document.head.appendChild(colStyleEl);
  }
  const rules = [];
  for (const col of LOG_COLUMNS) {
    if (!isColVisible(col.key)) {
      rules.push(`.logs-table .${col.cls} { display: none !important; }`);
    }
  }
  colStyleEl.textContent = rules.join('\n');
}

function renderColToggleMenu() {
  const list = document.getElementById('colToggleList');
  if (!list) return;
  list.innerHTML = '';
  for (const col of LOG_COLUMNS) {
    const visible = isColVisible(col.key);
    const item = document.createElement('label');
    item.className = 'logs-col-toggle-item';
    item.dataset.colKey = col.key;
    item.dataset.visible = String(visible);
    item.innerHTML = `<span class="logs-col-toggle-check"><svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="3" stroke-linecap="round" stroke-linejoin="round"><polyline points="20 6 9 17 4 12"/></svg></span><span>${t(col.i18n)}</span>`;
    item.addEventListener('click', (e) => {
      e.preventDefault();
      e.stopPropagation();
      const newVisible = !isColVisible(col.key);
      // 只记住与当前宽度默认值不同的选择，切回默认即恢复自动
      if (newVisible === defaultColVisible(col.key)) {
        delete colVisibility[col.key];
      } else {
        colVisibility[col.key] = newVisible;
      }
      item.dataset.visible = String(newVisible);
      saveColVisibility();
      applyColVisibility();
    });
    list.appendChild(item);
  }
}

function toggleColMenu() {
  const menu = document.getElementById('colToggleMenu');
  if (!menu) return;
  const isOpen = !menu.hidden;
  if (isOpen) {
    menu.hidden = true;
    return;
  }
  renderColToggleMenu();
  menu.hidden = false;

  const btn = document.querySelector('.logs-col-toggle-btn');
  if (btn) {
    const btnRect = btn.getBoundingClientRect();
    const container = menu.parentElement;
    const containerRect = container.getBoundingClientRect();
    menu.style.top = (btnRect.bottom - containerRect.top + 4) + 'px';
    menu.style.left = (btnRect.left - containerRect.left) + 'px';
  }
}

function closeColMenuOnClickOutside(e) {
  const menu = document.getElementById('colToggleMenu');
  if (!menu || menu.hidden) return;
  if (menu.contains(e.target)) return;
  if (e.target.closest('.logs-col-toggle-btn')) return;
  menu.hidden = true;
}

loadColVisibility();

function normalizeLogsFilterValue(value) {
  return String(value || '').trim().toLowerCase();
}

function logsFilterMatchesOption(value, options) {
  const normalizedValue = normalizeLogsFilterValue(value);
  if (!normalizedValue) return false;

  return (Array.isArray(options) ? options : []).some((option) => {
    const candidates = option && typeof option === 'object'
      ? [option.value, option.label]
      : [option];
    return candidates.some((candidate) => normalizeLogsFilterValue(candidate) === normalizedValue);
  });
}

function logsFilterMatchesExactValue(value, exactValue) {
  const normalizedValue = normalizeLogsFilterValue(value);
  return Boolean(normalizedValue) && normalizedValue === normalizeLogsFilterValue(exactValue);
}

function isExactLogsChannelNameFilter(value) {
  const channelNameOptions = (window.logsChannels || []).map(ch => ch && ch.name);
  return logsFilterMatchesOption(value, channelNameOptions) ||
    logsFilterMatchesExactValue(value, logsExactChannelNameValue);
}

function isExactLogsModelFilter(value) {
  return logsFilterMatchesOption(value, window.availableLogsModels || []) ||
    logsFilterMatchesExactValue(value, logsExactModelValue);
}

function getLogsChannelNameFilterKey(value, values) {
  return (values && values.channelNameExact) || isExactLogsChannelNameFilter(value)
    ? 'channel_name'
    : 'channel_name_like';
}

function getLogsModelFilterKey(value, values) {
  return (values && values.modelExact) || isExactLogsModelFilter(value) ? 'model' : 'model_like';
}

function rememberExactLogsFilters(filters = {}, urlParams = null) {
  const hasExactChannelName = urlParams
    ? urlParams.has('channel_name')
    : filters.channelNameExact === true;
  const hasExactModel = urlParams
    ? urlParams.has('model')
    : filters.modelExact === true;

  logsExactChannelNameValue = hasExactChannelName ? (filters.channelName || '') : '';
  logsExactModelValue = hasExactModel ? (filters.model || '') : '';
}

function normalizeLogsCustomTimeRange(range) {
  if (!range || typeof range !== 'object') return null;

  const startMs = Number(range.startMs ?? range.customStartTime);
  const endMs = Number(range.endMs ?? range.customEndTime);
  if (!Number.isFinite(startMs) || !Number.isFinite(endMs) || endMs <= startMs) {
    return null;
  }
  return {
    startMs: Math.trunc(startMs),
    endMs: Math.trunc(endMs),
    label: range.label || ''
  };
}

function appendLogsTimeRangeParams(params, filters) {
  const range = filters?.range || 'today';
  const query = typeof window.buildDateRangeQuery === 'function'
    ? window.buildDateRangeQuery(range, currentLogsCustomTimeRange)
    : `range=${encodeURIComponent(range)}`;
  new URLSearchParams(query).forEach((value, key) => {
    params.set(key, value);
  });
  return params;
}

let _scheduleLoadTimer = null;
function scheduleLoad() {
  if (_scheduleLoadTimer) clearTimeout(_scheduleLoadTimer);
  _scheduleLoadTimer = setTimeout(() => {
    _scheduleLoadTimer = null;
    load(true); // 自动刷新时跳过 loading 状态，避免闪烁
  }, 2000);
}

function toUnixMs(value) {
  if (value === undefined || value === null) return null;

  if (typeof value === 'number' && Number.isFinite(value)) {
    // 兼容：秒(10位) / 毫秒(13位)
    if (value > 1e12) return value;
    if (value > 1e9) return value * 1000;
    return value;
  }

  if (typeof value === 'string') {
    if (/^\d+$/.test(value)) {
      const n = parseInt(value, 10);
      if (!Number.isFinite(n)) return null;
      return n > 1e12 ? n : n * 1000;
    }
    const parsed = Date.parse(value);
    return Number.isNaN(parsed) ? null : parsed;
  }

  return null;
}

// 格式化字节数为可读形式（K/M/G）- 使用对数优化
function formatBytes(bytes) {
  if (bytes == null || bytes <= 0) return '';
  const UNITS = ['B', 'K', 'M', 'G'];
  const FACTOR = 1024;
  const i = Math.min(Math.floor(Math.log(bytes) / Math.log(FACTOR)), UNITS.length - 1);
  const value = bytes / Math.pow(FACTOR, i);
  return value.toFixed(i > 0 ? 1 : 0) + ' ' + UNITS[i];
}

function buildActiveRequestInfoContent(req) {
  const bytesInfo = formatBytes(req?.bytes_received);
  const hasBytes = !!bytesInfo;
  const infoDisplay = hasBytes
    ? t('logs.receivedBytes', { bytes: bytesInfo })
    : (req?.debug_log_available ? t('logs.upstreamDetails') : '-');
  const infoColor = hasBytes ? 'var(--success-600)' : 'var(--neutral-500)';
  const infoHtml = `<span style="color: ${infoColor};">${escapeHtml(infoDisplay)}</span>`;
  const activeRequestId = Number(req?.id);

  if (!req?.debug_log_available || !Number.isFinite(activeRequestId) || activeRequestId <= 0) {
    return infoHtml;
  }

  return `<span class="debug-log-link has-upstream-detail" data-active-request-id="${activeRequestId}" title="${escapeHtml(t('logs.debugLogTitle'))}">${infoHtml}</span>`;
}

// IP 地址掩码处理（隐藏最后两段）
function maskIP(ip) {
  if (!ip) return '';
  // 短地址（如 ::1 localhost）无需掩码
  if (ip.length <= 3) return ip;
  // IPv4: 192.168.1.100 -> 192.168.*.*
  if (ip.includes('.')) {
    const parts = ip.split('.');
    if (parts.length === 4) {
      return `${parts[0]}.${parts[1]}.*.*`;
    }
  }
  // IPv6: 简化处理，保留前两段
  if (ip.includes(':')) {
    const parts = ip.split(':');
    if (parts.length >= 2) {
      return `${parts[0]}:${parts[1]}::*`;
    }
  }
  return ip;
}

function clearActiveRequestsRows() {
  document.querySelectorAll('tr.pending-row').forEach(el => el.remove());
}

function activeRequestFingerprint(req) {
  if (!req || !req.channel_id) return ''; // 渠道未选中阶段不参与切换检测，避免初始化触发误刷新
  return `${req.channel_id}|${req.base_url || ''}|${req.api_key_used || ''}`;
}

function buildChannelTrigger(channelId, channelName, baseURL = '') {
  if (!channelId || !channelName) {
    return '<span style="color: var(--neutral-500);">-</span>';
  }

  // 桌面表格里渠道名可能被省略，提示里放全名
  const tooltip = [channelName, baseURL].filter(Boolean).map(escapeHtml).join('&#10;');
  return `<button type="button" class="channel-link" data-channel-id="${channelId}" title="${tooltip}">${escapeHtml(channelName)}</button>`;
}

function buildActiveRequestChannelDisplay(req) {
  if (!req.channel_id || !req.channel_name) {
    return '<span style="color: var(--neutral-500);">-</span>';
  }

  const channelHtml = buildChannelTrigger(req.channel_id, req.channel_name, req.base_url || '');
  return buildLogChannelCell(channelHtml, req.cost_multiplier, req.upstream_websocket);
}

function activeRequestStatusLabel(req) {
  switch (req?.upstream_status) {
    case 'receiving':
      return t('logs.upstreamStatusReceiving');
    case 'retrying':
      return t('logs.upstreamStatusRetrying');
    case 'requesting':
      return t('logs.upstreamStatusRequesting');
    default:
      return '-';
  }
}

function buildActiveRequestStatusHtml(req) {
  return `<span class="status-pending active-upstream-status">${escapeHtml(activeRequestStatusLabel(req))}</span>`;
}

function buildLogChannelCell(channelHtml, multiplierValue, upstreamWebsocket) {
  const badges = [];
  if (upstreamWebsocket === true) {
    badges.push('<sup class="log-channel-badge log-channel-websocket-badge">ws</sup>');
  }
  const multiplier = Number(multiplierValue);
  if (Number.isFinite(multiplier) && multiplier >= 0 && Math.abs(multiplier - 1) >= 1e-9) {
    const multiplierText = formatMultiplierText(multiplier);
    badges.push(`<sup class="log-channel-badge log-channel-multiplier-badge">${multiplierText}</sup>`);
  }
  if (badges.length === 0) return channelHtml;

  return `<span class="log-channel-cell">${channelHtml}<span class="log-channel-badges">${badges.join('')}</span></span>`;
}

function formatMultiplierText(multiplier) {
  return `${Number(multiplier.toFixed(2)).toString()}x`;
}

function buildLogChannelDisplay(entry) {
  const configInfo = entry.channel_name ||
    (entry.channel_id ? t('logs.channelFallback', { id: entry.channel_id }) :
      (entry.message === 'exhausted backends' ? t('logs.systemAllChannelsFailed') :
        entry.message === 'no available upstream (all cooled or none)' ? t('logs.systemNoUpstream') : t('logs.system')));
  const channelTooltip = entry.base_url ? ` title="${escapeHtml(entry.base_url)}"` : '';

  if (!entry.channel_id) {
    return `<span style="color: var(--neutral-500);"${channelTooltip}>${escapeHtml(configInfo)}</span>`;
  }

  const channelHtml = buildChannelTrigger(entry.channel_id, entry.channel_name || '', entry.base_url || '');
  return buildLogChannelCell(channelHtml, entry.cost_multiplier, entry.upstream_websocket);
}
// 生成流式标志HTML（公共函数，避免重复）
function getStreamFlagHtml(isStreaming) {
  const label = escapeHtml(t('logs.streamFlag'));
  return isStreaming
    ? `<span class="stream-flag">${label}</span>`
    : `<span class="stream-flag placeholder">${label}</span>`;
}

function buildTimingSeparatorHtml() {
  return '<span class="log-timing-separator" style="color: var(--neutral-400);">/</span>';
}

function buildFirstByteTimingHtml(seconds, text) {
  return `<span class="log-timing-first-byte" style="color: ${window.getFirstByteTimingColor(seconds)};">${text}</span>`;
}

function buildDurationTimingHtml(seconds, text) {
  return `<span class="log-timing-duration" style="color: ${window.getDurationTimingColor(seconds)};">${text}</span>`;
}

function buildActiveRequestTimingHtml(req, elapsedRaw, elapsedText) {
  if (!Number.isFinite(elapsedRaw)) return '-';

  const durationDisplay = buildDurationTimingHtml(elapsedRaw, `${elapsedText}s...`);
  if (req.is_streaming && req.client_first_byte_time > 0) {
    const firstByte = Number(req.client_first_byte_time);
    return `<span class="log-timing-pair">${buildFirstByteTimingHtml(firstByte, `${firstByte.toFixed(2)}s`)}${buildTimingSeparatorHtml()}${durationDisplay}</span>`;
  }
  return durationDisplay;
}

function normalizeThinkingEffortDisplay(value) {
  const effort = String(value || '').trim().toLowerCase();
  // thinking.type=disabled 表示思考关闭，等同未设置思考等级，不作为 badge 展示
  if (effort === 'disabled') return '';
  return effort;
}

// 动态思考改变了等级时显示“客户端等级→发送等级”，未改变只显示发送等级。
function thinkingEffortBadgeText(effort, clientEffort) {
  return clientEffort ? `${clientEffort}→${effort}` : effort;
}

// 业务日志的客户端原等级；只有客户端指定了等级且动态思考实际改变了它才返回。
function reasoningClientEffort(entry) {
  const decision = entry?.reasoning_decision;
  if (!decision || typeof decision !== 'object' || entry.client_protocol === 'system_one') return '';
  const sent = normalizeThinkingEffortDisplay(entry.thinking_effort);
  const client = normalizeThinkingEffortDisplay(decision.client_effort);
  return sent && client && sent !== client ? client : '';
}

function normalizeReasoningTokens(value) {
  const n = Number(value);
  return Number.isFinite(n) && n > 0 ? Math.trunc(n) : 0;
}

function buildThinkingEffortBadge(thinkingEffort, reasoningTokens, clientEffort = '') {
  const effort = normalizeThinkingEffortDisplay(thinkingEffort);
  const tokens = normalizeReasoningTokens(reasoningTokens);
  if (!effort && tokens === 0) return '';
  const effortText = effort ? thinkingEffortBadgeText(effort, clientEffort) : '';
  const text = [effortText, tokens > 0 ? String(tokens) : '']
    .filter(Boolean)
    .join(' ');
  const titleParts = [];
  if (effort) titleParts.push(escapeHtml(t('logs.titleThinkingEffort', { effort: effortText })));
  if (tokens > 0) titleParts.push(escapeHtml(t('logs.titleReasoningTokens', { tokens })));
  const title = titleParts.join('&#10;');
  // 角标是粗体，粗体 → 的字形与重定向箭头不同；箭头单独取消加粗以保持一致
  const html = escapeHtml(text).replace('→', '<span class="thinking-effort-arrow">→</span>');
  return `<sup class="thinking-effort-badge" title="${title}">${html}</sup>`;
}

// 判断两个模型名是否只是前缀/后缀写法不同，此类差异不算模型重定向：
// - gemini-3.6-flash-high vs gemini-3.6-flash（变体后缀）
// - vanchin/deepseek-v4-pro-0813 vs deepseek-v4-pro-0813（渠道前缀）
// - deepseek-v4-pro-ga-260813 vs deepseek-v4-pro-0813（共享首尾，中间展开）
function isPrefixOrSuffixVariant(model, actualModel) {
  if (!model || !actualModel) return false;
  const a = String(model).toLowerCase();
  const b = String(actualModel).toLowerCase();
  if (a === b) return true;
  const short = a.length <= b.length ? a : b;
  const long = a.length <= b.length ? b : a;
  if (long.startsWith(short) || long.endsWith(short)) return true;
  let prefixLen = 0;
  while (prefixLen < short.length && short[prefixLen] === long[prefixLen]) prefixLen++;
  let suffixLen = 0;
  while (suffixLen < short.length - prefixLen &&
         short[short.length - 1 - suffixLen] === long[long.length - 1 - suffixLen]) suffixLen++;
  return prefixLen > 0 && suffixLen > 0 && prefixLen + suffixLen === short.length;
}

/**
 * @brief 展示请求与响应模型，悬停保留转发信息；隐藏渠道时隐藏上游模型信息。
 * @param model 请求模型。
 * @param actualModel 实际转发模型，空表示未重定向。
 * @param responseModel 上游响应声明的模型，缺失时展示转发模型。
 * @param thinkingEffort 生效的思考等级。
 * @param reasoningTokens 推理 token 数。
 * @param clientEffort 客户端请求的思考等级。
 * @return 已转义的模型展示 HTML。
 */
function buildLogModelDisplay(model, actualModel, responseModel, thinkingEffort, reasoningTokens, clientEffort = '') {
  if (!model) {
    return '<span style="color: var(--neutral-500);">-</span>';
  }

  const showUpstream = !window.shouldHideChannels?.();
  const displayedModel = responseModel || actualModel;
  const redirected = showUpstream && displayedModel && displayedModel !== model && !isPrefixOrSuffixVariant(model, displayedModel);
  const effort = normalizeThinkingEffortDisplay(thinkingEffort);
  const tokens = normalizeReasoningTokens(reasoningTokens);
  const classes = ['model-tag'];
  const titleParts = [];
  if (showUpstream && (actualModel || responseModel)) {
    titleParts.push(escapeHtml(t('logs.titleRequestedModel', { model })));
    titleParts.push(escapeHtml(t('logs.titleForwardedModel', { model: actualModel || model })));
    if (responseModel) titleParts.push(escapeHtml(t('logs.titleResponseModel', { model: responseModel })));
  }
  if (effort) {
    classes.push('model-thinking');
    titleParts.push(escapeHtml(t('logs.titleThinkingEffort', { effort: thinkingEffortBadgeText(effort, clientEffort) })));
  }
  if (tokens > 0) {
    classes.push('model-thinking');
    titleParts.push(escapeHtml(t('logs.titleReasoningTokens', { tokens })));
  }
  const title = titleParts.length > 0 ? ` title="${titleParts.join('&#10;')}"` : '';
  const badgeHtml = effort || tokens > 0
    ? `<span class="model-badges">${buildThinkingEffortBadge(effort, tokens, clientEffort)}</span>`
    : '';

  return `<span class="model-display">
      <span class="${classes.join(' ')}"${title}>
        <span class="model-text">${escapeHtml(model)}</span>
        ${redirected ? `<span class="model-actual"><span aria-hidden="true">→</span><span class="model-text">${escapeHtml(displayedModel)}</span></span>` : ''}
      </span>
      ${badgeHtml}
    </span>`;
}

function getLogMobileLabels() {
  return {
    time: escapeHtml(t('logs.colTime')),
    ip: escapeHtml(t('logs.colIP')),
    tokenDesc: escapeHtml(t('logs.colTokenDesc')),
    apiKey: escapeHtml(t('logs.colApiKey')),
    channel: escapeHtml(t('logs.colChannel')),
    model: escapeHtml(t('common.model')),
    status: escapeHtml(t('logs.statusCode')),
    timing: escapeHtml(t('logs.colTiming')),
    speed: escapeHtml(t('logs.colSpeed')),
    input: escapeHtml(t('logs.colInput')),
    output: escapeHtml(t('logs.colOutput')),
    cacheRead: escapeHtml(t('logs.colCacheRead')),
    cacheWrite: escapeHtml(t('logs.colCacheWrite')),
    cacheUtil: escapeHtml(t('logs.colCacheUtil')),
    cost: escapeHtml(t('logs.colCost')),
    message: escapeHtml(t('logs.colMessage'))
  };
}

function buildActiveRequestTokenDescDisplay(req) {
  const tokenId = Number(req?.token_id);
  if (!Number.isFinite(tokenId) || tokenId <= 0) return '';

  const token = (Array.isArray(authTokens) ? authTokens : [])
    .find(item => Number(item?.id) === tokenId);
  const label = token?.description || `Token #${tokenId}`;
  const labelText = String(label || '');
  const displayLabel = token?.description && labelText.length > 7
    ? `${labelText.slice(0, 3)}.${labelText.slice(-3)}`
    : labelText;
  return `<span title="${escapeHtml(label)}">${escapeHtml(displayLabel)}</span>`;
}

function formatLogTokenDescLabel(label) {
  const text = String(label || '');
  return text.length > 7 ? `${text.slice(0, 3)}.${text.slice(-3)}` : text;
}

function buildLogTokenDescDisplay(label) {
  const text = String(label || '');
  if (!text) return '<span style="color: var(--neutral-500);">-</span>';
  return `<span class="logs-token-desc-text" title="${escapeHtml(text)}">${escapeHtml(formatLogTokenDescLabel(text))}</span>`;
}

function renderLogSourceBadge(logSource) {
  switch (logSource) {
    case 'scheduled_check':
      return `<span class="log-source-badge log-source-badge--scheduled">${escapeHtml(t('logs.sourceScheduledCheckBadge'))}</span>`;
    case 'manual_test':
      return `<span class="log-source-badge log-source-badge--manual">${escapeHtml(t('logs.sourceManualTestBadge'))}</span>`;
    case 'manual_chat':
      return `<span class="log-source-badge log-source-badge--manual">${escapeHtml(t('logs.sourceManualChatBadge'))}</span>`;
    case 'checkin':
      return `<span class="log-source-badge log-source-badge--checkin">${escapeHtml(t('logs.sourceCheckinBadge'))}</span>`;
    case 'count_tokens':
      return `<span class="log-source-badge log-source-badge--scheduled">${escapeHtml(t('logs.sourceCountTokensBadge'))}</span>`;
    default:
      return '';
  }
}

const LOG_PRIVACY_GROUPS = [
  ['secret', 'settings.privacyRedaction.secrets'],
  ['personal', 'settings.privacyRedaction.personal'],
  ['word', 'settings.privacyRedaction.wordsTitle'],
  ['custom', 'settings.privacyRedaction.rules']
];

/**
 * @brief 将日志中的脱敏扫描纳秒数转换为易读的时长。
 * @param ns 日志 API 的耗时，缺省或零表示无记录。
 * @return 带单位的时长，无记录时为空字符串。
 */
function formatLogPrivacyDuration(ns) {
  if (!Number.isFinite(ns) || ns <= 0) return '';
  if (ns < 1e3) return `${ns} ns`;
  // 按舍入后的值选单位，避免 999999 ns 显示为 1000.0 µs
  const micros = Number((ns / 1e3).toFixed(1));
  if (micros < 1e3) return `${micros.toFixed(1)} µs`;
  const millis = Number((ns / 1e6).toFixed(1));
  if (millis < 1e3) return `${millis.toFixed(1)} ms`;
  return `${(ns / 1e9).toFixed(2)} s`;
}

/**
 * @brief 在日志信息列展示脱敏替换总数，悬停时显示分类计数。
 * @param masked 日志 API 返回的分类替换数。
 * @return 脱敏徽章 HTML，无替换时为空字符串。
 */
function renderLogPrivacyBadge(masked) {
  if (!masked) return '';
  const groups = LOG_PRIVACY_GROUPS
    .map(([key, labelKey]) => [t(labelKey), masked[key] || 0])
    .filter(([, count]) => count > 0);
  if (!groups.length) return '';
  const total = groups.reduce((sum, [, count]) => sum + count, 0);
  const title = t('logs.privacyMaskedTitle', {groups: groups.map(([label, count]) => `${label} ${count}`).join(' · ')});
  return `<span class="log-privacy-badge" title="${escapeHtml(title)}">🛡︎ ${total}</span>`;
}

function canInspectDebugLog(entry) {
  const isTokenSession = typeof window.isAPITokenRole === 'function' && window.isAPITokenRole();
  // count_tokens 本地估算没有渠道，但同样可能带 debug 记录。
  const isChannelless = entry?.log_source === 'count_tokens';
  return !isTokenSession && (Number(entry?.channel_id) > 0 || (isChannelless && Number(entry?.id) > 0));
}

function reasoningValueText(value) {
  const key = 'logs.reasoningValue.' + value;
  const text = t(key);
  return text === key ? value : text;
}

// Only the System One row describes the judgment; a business row's level change
// is shown on the model badge.
function reasoningDecisionDescription(entry) {
  const decision = entry?.reasoning_decision;
  if (!decision || typeof decision !== 'object') return '';
  if (entry.client_protocol === 'system_one') {
    if (decision.status === 'manual_test') return t('logs.reasoning.manualTest');
    if (decision.status === 'fallback') return t('logs.reasoning.failed', {reason: reasoningValueText(decision.reason || '')});
    if (!decision.suggested_effort) return '';
    const confidence = Number.isFinite(decision.confidence) ? t('logs.reasoning.confidence', {value: decision.confidence.toFixed(2)}) : '';
    return t('logs.reasoning.judged', {effort: decision.suggested_effort}) + confidence;
  }
  return '';
}

/**
 * @brief 解释一条日志的四向流量字段，区分未记录与客户端侧缺失。
 * @param entry 日志 API 条目；四个流量字段为整数字节，未记录时整个字段缺省。
 * @return state 为 none（旧日志或未计量）、upstream_only（客户端收发量记在本次请求的最后一条日志上）
 *         或 full；client、upstream、total 为 {in, out} 字节数，缺失的一侧为 null。
 *         upstream_only 时 total 只含上游侧。
 */
function describeLogTraffic(entry) {
  const side = (received, sent) => (received === undefined ? null : { in: received, out: sent });
  const client = side(entry.client_in, entry.client_out);
  const upstream = side(entry.upstream_in, entry.upstream_out);
  if (!upstream) return { state: 'none', client: null, upstream: null, total: null };
  if (!client) return { state: 'upstream_only', client, upstream, total: upstream };
  return { state: 'full', client, upstream, total: { in: client.in + upstream.in, out: client.out + upstream.out } };
}

/**
 * @brief 流量表缺失状态对应的说明文案键；full 状态无说明
 */
const LOG_TRAFFIC_NOTE_KEYS = {
  none: 'logs.trafficNotRecorded',
  upstream_only: 'logs.trafficUpstreamOnlyNote'
};

/**
 * @brief 生成日志详情中的流量表。
 * @param entry 日志 API 条目。
 * @return 表格及缺失说明的 HTML；缺失的数值显示「—」。
 */
function buildLogTrafficHtml(entry) {
  const { state, client, upstream, total } = describeLogTraffic(entry);
  const value = (bytes) => (bytes === undefined ? '—' : window.formatTrafficBytes(bytes));
  const row = (labelKey, bytes) => `<tr><th scope="row">${escapeHtml(t(labelKey))}</th>${[
    bytes?.in,
    bytes?.out,
    bytes ? bytes.in + bytes.out : undefined
  ].map(cell => `<td>${escapeHtml(value(cell))}</td>`).join('')}</tr>`;
  const head = ['traffic.in', 'traffic.out', 'traffic.sum']
    .map(key => `<th scope="col">${escapeHtml(t(key))}</th>`).join('');
  const noteKey = LOG_TRAFFIC_NOTE_KEYS[state];
  return `<table class="log-traffic-table">
    <caption>${escapeHtml(t('logs.trafficTitle'))}</caption>
    <thead><tr><td></td>${head}</tr></thead>
    <tbody>
      ${row('logs.trafficClient', client)}
      ${row('logs.trafficUpstream', upstream)}
      ${row(state === 'upstream_only' ? 'logs.trafficUpstreamTotal' : 'traffic.sum', total)}
    </tbody>
  </table>${noteKey ? `<p class="log-traffic-note">${escapeHtml(t(noteKey))}</p>` : ''}`;
}

/**
 * @brief 生成日志消息及详情入口，传递本条日志的脱敏耗时。
 * @param entry 日志 API 条目。
 * @return 转义后的消息及徽章 HTML。
 */
function buildLogMessageContent(entry) {
  const badgeHtml = renderLogSourceBadge(entry.log_source || 'proxy') + renderLogPrivacyBadge(entry.privacy_masked);
  const badges = badgeHtml ? `<span class="log-badges">${badgeHtml}</span>` : '';
  const decisionText = reasoningDecisionDescription(entry);
  const messageText = escapeHtml([entry.message, decisionText].filter(Boolean).join(' · '));
  if (!badges && !messageText) {
    return '';
  }

  // 桌面端按行数截断长错误，完整文本保留在 title 与 Debug 详情中
  const titleAttr = messageText ? ` title="${messageText}"` : '';
  const logId = Number(entry?.id);
  let inner;
  if (!(logId > 0)) {
    inner = `<span class="logs-message-text"${titleAttr}>${messageText}</span>`;
  } else {
    const privacyMaskNS = entry.privacy_mask_ns;
    const privacyAttr = Number.isFinite(privacyMaskNS) && privacyMaskNS > 0 ? ` data-privacy-mask-ns="${privacyMaskNS}"` : '';
    inner = `<span class="logs-message-text debug-log-link has-upstream-detail" data-log-id="${logId}"${privacyAttr}${titleAttr}>${messageText}</span>`;
  }
  return `${badges}${inner}`;
}

function getLogCostInfo(entry) {
  const standardCost = Number(entry?.cost) || 0;
  if (standardCost <= 0) return null;

  const rawMultiplier = Number(entry?.cost_multiplier);
  const multiplier = (Number.isFinite(rawMultiplier) && rawMultiplier >= 0) ? rawMultiplier : 1;
  const responseEffectiveCost = Number(entry?.effective_cost);
  const effectiveCost = Number.isFinite(responseEffectiveCost)
    ? responseEffectiveCost
    : standardCost * multiplier;

  return getCostDisplayInfo(standardCost, effectiveCost);
}

function formatLogCostFormulaValue(value) {
  const numeric = Number(value);
  if (!Number.isFinite(numeric) || numeric === 0) return '$0';
  return `$${numeric.toFixed(9).replace(/\.?0+$/, '')}`;
}

function buildLogCostTooltip(entry, costInfo) {
  const breakdown = entry?.cost_breakdown;
  if (!costInfo || !breakdown) return '';

  const components = [
    ['logs.costTooltipInput', breakdown.input],
    ['logs.costTooltipOutput', breakdown.output],
    ['logs.costTooltipCacheRead', breakdown.cache_read],
    ['logs.costTooltipCacheWrite', breakdown.cache_write]
  ];
  return components.map(([labelKey, component]) => t('logs.costTooltipLine', {
    label: t(labelKey),
    price: formatLogCostFormulaValue(component?.price_per_million),
    quantity: (Number(component?.quantity) || 0).toLocaleString(),
    cost: formatLogCostFormulaValue(component?.cost)
  })).join('\n');
}

function buildLogCostDisplay(entry, costInfo = getLogCostInfo(entry)) {
  // 决策调用（请求协议 System One）缺 usage 或定价时成本未知；业务日志的同名标记只是决策元数据。
  if (entry?.reasoning_decision?.cost_unknown && entry?.client_protocol === 'system_one') return escapeHtml(t('logs.costUnknown'));
  if (!costInfo) return '';

  const badgeParts = [];

  const tierMultiplier = Number(entry?.cost_breakdown?.service_tier_multiplier);
  if (Number.isFinite(tierMultiplier) && tierMultiplier > 0 && Math.abs(tierMultiplier - 1) >= 1e-9) {
    const multiplierText = formatMultiplierText(tierMultiplier);
    switch (entry?.service_tier) {
      case 'priority':
        badgeParts.push(`<sup class="log-cost-badge log-cost-badge--priority">${multiplierText}</sup>`);
        break;
      case 'flex':
        badgeParts.push(`<sup class="log-cost-badge log-cost-badge--flex">${multiplierText}</sup>`);
        break;
      case 'fast':
        badgeParts.push(`<sup class="log-cost-badge log-cost-badge--fast">\u26A1${multiplierText}</sup>`);
        break;
    }
  }

  const badgesHtml = badgeParts.length
    ? `<span class="log-cost-badges">${badgeParts.join('')}</span>`
    : '';
  const costClasses = `log-cost${costInfo.hasMultiplier ? ' log-cost--with-multiplier' : ''}${badgeParts.length ? ' log-cost--with-badges' : ''}`;
  const openingTag = `<span class="${costClasses}">`;

  if (!costInfo.hasMultiplier) {
    return `${openingTag}${badgesHtml}<span class="log-cost-effective">${formatCost(costInfo.standardCost, 3)}</span></span>`;
  }

  return `${openingTag}${badgesHtml}<span class="log-cost-standard">${formatCost(costInfo.standardCost, 3)}</span><span class="log-cost-effective">${formatCost(costInfo.effectiveCost, 3)}</span></span>`;
}

function formatDebugSettingValue(setting) {
  if (!setting || setting.value === undefined || setting.value === null || setting.value === '') {
    return '-';
  }

  const rawValue = String(setting.value).trim();
  switch (setting.key) {
    case 'debug_log_enabled':
      return (rawValue === 'true' || rawValue === '1')
        ? t('logs.debugSettingEnabledOn')
        : t('logs.debugSettingEnabledOff');
    case 'debug_log_retention_minutes':
      return t('logs.debugSettingRetentionMinutes', { minutes: rawValue });
    default:
      return rawValue;
  }
}

function buildDebugLogUnavailableHtml(data, privacyMaskNS) {
  const duration = formatLogPrivacyDuration(privacyMaskNS);
  const enabledSetting = data?.debug_log_enabled || null;
  const retentionSetting = data?.debug_log_retention_minutes || null;
  const enabledValue = String(enabledSetting?.value || '').trim().toLowerCase();
  const isDebugEnabled = enabledValue === 'true' || enabledValue === '1';
  const hasExplicitEnabledValue = enabledValue !== '';
  const hintKey = hasExplicitEnabledValue
    ? (isDebugEnabled ? 'logs.debugUnavailableHintExpired' : 'logs.debugUnavailableHintDisabled')
    : 'logs.debugUnavailableHintGeneric';

  return `
    <div class="debug-log-unavailable">
      <div class="debug-log-unavailable__title">${escapeHtml(t('logs.debugUnavailableTitle'))}</div>
      ${duration ? `<div>${escapeHtml(t('logs.privacyMaskDuration', { duration }))}</div>` : ''}
      <div class="debug-log-unavailable__hint">${escapeHtml(t(hintKey))}</div>
      <div class="debug-log-unavailable__settings-title">${escapeHtml(t('logs.debugUnavailableSettingsTitle'))}</div>
      <div class="debug-log-unavailable__settings">
        <div class="debug-log-unavailable__row">
          <span class="debug-log-unavailable__label">${escapeHtml(t('settings.desc.debug_log_enabled'))}</span>
          <span class="debug-log-unavailable__value">${escapeHtml(formatDebugSettingValue(enabledSetting))}</span>
        </div>
        <div class="debug-log-unavailable__row">
          <span class="debug-log-unavailable__label">${escapeHtml(t('settings.desc.debug_log_retention_minutes'))}</span>
          <span class="debug-log-unavailable__value">${escapeHtml(formatDebugSettingValue(retentionSetting))}</span>
        </div>
      </div>
    </div>
  `;
}

function calculateLogSpeed(entry) {
  return calculateTokenSpeed(
    Number(entry?.output_tokens),
    Number(entry?.duration),
    entry?.is_streaming ? Number(entry?.first_byte_time) : 0,
    entry?.reasoning_tokens
  );
}

async function load(skipLoading = false) {
  if (logsLoadInFlight) {
    logsLoadPending = true;
    return;
  }
  logsLoadInFlight = true;
  try {
    if (!skipLoading) {
      renderLogsLoading();
    }

    const params = buildLogsRequestParams();
    const response = await fetchAPIWithAuth('/dashboard/logs?' + params.toString());
    if (!response.success) throw new Error(response.error || t('logs.loadLogsFailed'));

    const data = response.data || [];

    // 把日志中出现的渠道/模型合并进筛选下拉（无需刷新页面）
    mergeLogsFilterOptions(data);

    // 精确计算总页数（基于后端返回的count字段）
    if (typeof response.count === 'number') {
      totalLogs = response.count;
      totalLogsPages = Math.ceil(totalLogs / logsPageSize) || 1;
    } else if (Array.isArray(data)) {
      // 降级方案：后端未返回count时使用旧逻辑
      if (data.length === logsPageSize) {
        totalLogsPages = Math.max(currentLogsPage + 1, totalLogsPages);
      } else if (data.length < logsPageSize && currentLogsPage === 1) {
        totalLogsPages = 1;
      } else if (data.length < logsPageSize) {
        totalLogsPages = currentLogsPage;
      }
    }

    updatePagination();

    // 自动刷新时，保存现有 pending 行以避免闪烁
    const pendingRows = skipLoading ? Array.from(document.querySelectorAll('tr.pending-row')) : [];

    renderLogs(data);

    // 立即恢复 pending 行（后续活动请求推送会再更新）
    if (skipLoading && pendingRows.length > 0) {
      const tbody = document.getElementById('tbody');
      const firstRow = tbody.firstChild;
      const fragment = document.createDocumentFragment();
      pendingRows.forEach(row => fragment.appendChild(row));
      tbody.insertBefore(fragment, firstRow);
    }

    // 第一页时用最近一次推送的数据即时刷新进行中请求（轮询由 ui.js 统一驱动）
    if (currentLogsPage === 1) {
      handleActiveRequestsData(latestActiveRequests);
    } else {
      lastActiveRequestStates = null;
      clearActiveRequestsRows();
    }

  } catch (error) {
    console.error('加载日志失败:', error);
    try { if (window.showError) window.showError(t('logs.loadLogsFailed')); } catch (_) { }
    renderLogsError();
  } finally {
    logsLoadInFlight = false;
    if (logsLoadPending) {
      logsLoadPending = false;
      scheduleLoad();
    }
  }
}

// 根据当前筛选条件过滤活跃请求
function filterActiveRequests(requests) {
  const filters = getLogsFilters();
  const channelName = normalizeLogsFilterValue(filters.channelName);
  const model = normalizeLogsFilterValue(filters.model);
  const channelNameExact = filters.channelNameExact;
  const modelExact = filters.modelExact;
  const clientProtocol = normalizeLogsFilterValue(filters.clientProtocol);
  const tokenId = (document.getElementById('f_auth_token')?.value || '').trim();

  return requests.filter(req => {
    if (channelName) {
      const name = normalizeLogsFilterValue(typeof req.channel_name === 'string' ? req.channel_name : '');
      if (channelNameExact ? name !== channelName : !name.includes(channelName)) return false;
    }
    if (model) {
      const reqModel = normalizeLogsFilterValue(req.model || '');
      if (modelExact ? reqModel !== model : !reqModel.includes(model)) return false;
    }
    if (clientProtocol && normalizeLogsFilterValue(req.client_protocol) !== clientProtocol) return false;
    // 令牌ID精确匹配
    if (tokenId) {
      if (req.token_id === undefined || req.token_id === null || req.token_id === 0) return false;
      if (String(req.token_id) !== tokenId) return false;
    }
    return true;
  });
}

function shouldSkipActiveRequestsFetch(hours, status, logSource) {
  if (hours && hours !== 'today') return true;
  if (status) return true;
  return logSource !== 'proxy' && logSource !== 'all';
}

// 处理从 ui.js 推送的活动请求数据（不再自行发起网络请求）
function handleActiveRequestsData(rawActiveRequests) {
  latestActiveRequests = Array.isArray(rawActiveRequests) ? rawActiveRequests : [];

  // 非第一页不展示进行中请求
  if (currentLogsPage !== 1) {
    if (lastActiveRequestStates !== null) {
      lastActiveRequestStates = null;
      clearActiveRequestsRows();
    }
    return;
  }

  // 筛选条件不匹配时跳过
  const hours = (document.getElementById('f_hours')?.value || '').trim();
  const status = logsStatusCombobox
    ? String(logsStatusCombobox.getValue() || '').trim()
    : (document.getElementById('f_status')?.value || '').trim();
  const logSource = (document.getElementById('f_log_source')?.value || 'proxy').trim();
  if (shouldSkipActiveRequestsFetch(hours, status, logSource)) {
    clearActiveRequestsRows();
    lastActiveRequestStates = null;
    return;
  }

  // 进行中的请求（尚未落库）所属渠道/模型也补充进筛选下拉
  mergeLogsFilterOptions(latestActiveRequests);

  // 检测"需要刷新日志"：ID 消失（请求结束）或 fingerprint 变化（渠道/Key/URL 切换 → 上次尝试已失败并写入日志）
  const currentStates = new Map();
  for (const req of latestActiveRequests) {
    if (req && (req.id !== undefined && req.id !== null)) {
      currentStates.set(String(req.id), activeRequestFingerprint(req));
    }
  }
  if (lastActiveRequestStates !== null) {
    let needRefresh = false;
    for (const [id, lastFp] of lastActiveRequestStates) {
      const currentFp = currentStates.get(id);
      if (currentFp === undefined) {
        needRefresh = true; // 请求消失 = 已结束
        break;
      }
      if (lastFp && currentFp && lastFp !== currentFp) {
        needRefresh = true; // 同 ID 切换了渠道/Key/URL = 上次尝试已写日志
        break;
      }
    }
    if (needRefresh && currentLogsPage === 1) {
      scheduleLoad();
    }
  }
  lastActiveRequestStates = currentStates;

  // 根据当前筛选条件过滤（只影响展示，不影响完成检测）
  const activeRequests = filterActiveRequests(latestActiveRequests);

  renderActiveRequests(activeRequests);
}

// 已触发中断但尚未看到上游换轮的请求：id -> 触发时的 start_time（毫秒）。
// 中断生效后代理会切换渠道并重置 start_time，届时按钮恢复可点。
const abortingActiveRequests = new Map();

function buildActiveRequestAbortHtml(req, id, startMs) {
  if (!req.abortable) return '';
  const pending = abortingActiveRequests.has(id);
  const label = pending
    ? (typeof t === 'function' ? t('logs.aborting') : '中断中')
    : (typeof t === 'function' ? t('logs.abort') : '中断');
  return `<button type="button" class="logs-abort-btn" data-abort-request-id="${escapeHtml(id)}"`
    + ` data-abort-start="${startMs || 0}"${pending ? ' disabled' : ''}>${escapeHtml(label)}</button>`;
}

// 渲染进行中的请求（按 ID diff 更新，避免无意义的 DOM churn）
function renderActiveRequests(activeRequests) {
  const tbody = document.getElementById('tbody');
  if (!tbody) return;

  const activeIds = new Set();
  const totalCols = getTableColspan();
  const logMobileLabels = getLogMobileLabels();
  const firstNonPending = tbody.querySelector('tr:not(.pending-row)');

  for (const req of (activeRequests || [])) {
    const id = String(req.id);
    activeIds.add(id);

    const startMs = toUnixMs(req.start_time);
    // 中断已生效（上游换了一轮）就撤掉「中断中」，让操作员能中断新的尝试
    if (abortingActiveRequests.has(id) && abortingActiveRequests.get(id) !== startMs) {
      abortingActiveRequests.delete(id);
    }
    const elapsedRaw = startMs ? Math.max(0, (Date.now() - startMs) / 1000) : null;
    const elapsed = elapsedRaw !== null ? elapsedRaw.toFixed(1) : '-';
    const streamFlag = getStreamFlagHtml(req.is_streaming);

    const durationDisplay = startMs ? buildActiveRequestTimingHtml(req, elapsedRaw, elapsed) : '-';

    const channelDisplay = buildActiveRequestChannelDisplay(req);
    const statusDisplay = buildActiveRequestStatusHtml(req);
    const modelDisplay = buildLogModelDisplay(req.model, '', '', req.thinking_effort, req.reasoning_tokens, req.client_effort);
    const tokenDescDisplay = buildActiveRequestTokenDescDisplay(req);
    const tokenDescCellClass = `logs-col-token-desc${tokenDescDisplay ? '' : ' mobile-empty-cell'}`;
    const abortDisplay = buildActiveRequestAbortHtml(req, id, startMs);
    const speedCellClass = `logs-col-speed${abortDisplay ? '' : ' mobile-empty-cell'}`;

    // Key显示
    let keyDisplay = '<span style="color: var(--neutral-500);">-</span>';
    if (req.api_key_used) {
      keyDisplay = `<span class="logs-api-key-text logs-mono-text">${escapeHtml(req.api_key_used)}</span>`;
    }

    const infoContent = buildActiveRequestInfoContent(req);

    let existingRow = tbody.querySelector(`tr.pending-row[data-req-id="${id}"]`);

    if (existingRow) {
      // 更新现有行的动态字段
      const timingCell = existingRow.querySelector('.logs-col-timing');
      if (timingCell) timingCell.innerHTML = `${durationDisplay} ${streamFlag}`;
      const channelCell = existingRow.querySelector('.logs-col-channel');
      if (channelCell) channelCell.innerHTML = channelDisplay;
      const statusCell = existingRow.querySelector('.logs-col-status');
      if (statusCell) statusCell.innerHTML = statusDisplay;
      const compactStatus = existingRow.querySelector('.active-upstream-status');
      if (compactStatus && !statusCell) compactStatus.textContent = activeRequestStatusLabel(req);
      const msgCell = existingRow.querySelector('.logs-col-message');
      if (msgCell) msgCell.innerHTML = infoContent;
      // 动态思考在发送时才确定等级，晚于行创建
      const modelCell = existingRow.querySelector('.logs-col-model, .active-model-slot');
      if (modelCell) modelCell.innerHTML = modelDisplay;
      // 中断入口随渠道切换与中断状态变化，必须每轮重画
      const speedCell = existingRow.querySelector('.logs-col-speed');
      if (speedCell) {
        speedCell.innerHTML = abortDisplay;
        speedCell.classList.toggle('mobile-empty-cell', !abortDisplay);
      } else {
        const compactAbort = existingRow.querySelector('.active-abort-slot');
        if (compactAbort) compactAbort.innerHTML = abortDisplay;
      }
    } else {
      // 创建新行
      const row = document.createElement('tr');
      row.className = 'mobile-card-row pending-row';
      row.setAttribute('data-req-id', id);
      if (totalCols < 8) {
        row.innerHTML = `
            <td colspan="${totalCols}">
              ${statusDisplay}
              <span style="margin-left: 8px;">${formatTime(req.start_time)}</span>
              <span class="logs-mono-text" style="margin-left: 8px;" title="${escapeHtml(req.client_ip || '')}">${escapeHtml(maskIP(req.client_ip) || '-')}</span>
              <span class="active-model-slot" style="margin-left: 8px;">${modelDisplay}</span>
              <span style="margin-left: 8px;">${durationDisplay} ${streamFlag}</span>
              <span style="margin-left: 8px;">${infoContent}</span>
              <span class="active-abort-slot" style="margin-left: 8px;">${abortDisplay}</span>
            </td>
          `;
      } else {
        row.innerHTML = `
            <td class="logs-col-time" data-mobile-label="${logMobileLabels.time}" style="white-space: nowrap;">${formatTime(req.start_time)}</td>
            <td class="logs-col-ip logs-mono-text" data-mobile-label="${logMobileLabels.ip}" style="white-space: nowrap;" title="${escapeHtml(req.client_ip || '')}">${escapeHtml(maskIP(req.client_ip) || '-')}</td>
            <td class="${tokenDescCellClass}" data-mobile-label="${logMobileLabels.tokenDesc}" style="white-space: nowrap;">${tokenDescDisplay}</td>
            <td class="logs-col-api-key" data-mobile-label="${logMobileLabels.apiKey}" style="text-align: center; white-space: nowrap;">${keyDisplay}</td>
            <td class="logs-col-channel" data-mobile-label="${logMobileLabels.channel}" style="text-align: left;">${channelDisplay}</td>
            <td class="logs-col-model" data-mobile-label="${logMobileLabels.model}">${modelDisplay}</td>
            <td class="logs-col-status" data-mobile-label="${logMobileLabels.status}">${statusDisplay}</td>
            <td class="logs-col-timing" data-mobile-label="${logMobileLabels.timing}" style="text-align: right; white-space: nowrap;">${durationDisplay} ${streamFlag}</td>
            <td class="${speedCellClass}" data-mobile-label="${logMobileLabels.speed}" style="text-align: right; white-space: nowrap;">${abortDisplay}</td>
            <td class="logs-col-input mobile-empty-cell" data-mobile-label="${logMobileLabels.input}" style="text-align: right; white-space: nowrap;"></td>
            <td class="logs-col-output mobile-empty-cell" data-mobile-label="${logMobileLabels.output}" style="text-align: right; white-space: nowrap;"></td>
            <td class="logs-col-cache-read mobile-empty-cell" data-mobile-label="${logMobileLabels.cacheRead}" style="text-align: right; white-space: nowrap;"></td>
            <td class="logs-col-cache-write mobile-empty-cell" data-mobile-label="${logMobileLabels.cacheWrite}" style="text-align: right; white-space: nowrap;"></td>
            <td class="logs-col-cache-util mobile-empty-cell" data-mobile-label="${logMobileLabels.cacheUtil}" style="text-align: right; white-space: nowrap;"></td>
            <td class="logs-col-cost mobile-empty-cell" data-mobile-label="${logMobileLabels.cost}" style="text-align: right; white-space: nowrap;"></td>
            <td class="logs-col-message" data-mobile-label="${logMobileLabels.message}">${infoContent}</td>
          `;
      }
      tbody.insertBefore(row, firstNonPending);
    }
  }

  // 移除已消失的 pending 行
  tbody.querySelectorAll('tr.pending-row').forEach(row => {
    if (!activeIds.has(row.getAttribute('data-req-id'))) {
      row.remove();
    }
  });
  // 请求结束后清理中断标记，避免 Map 无限增长
  for (const id of abortingActiveRequests.keys()) {
    if (!activeIds.has(id)) abortingActiveRequests.delete(id);
  }
}

// 中断当前渠道：响应未提交则切下一渠道，已提交则终止请求。
async function abortActiveRequest(button) {
  const id = button.dataset.abortRequestId;
  if (!id || abortingActiveRequests.has(id)) return;

  const confirmed = await window.showConfirm({
    message: t('logs.abortConfirm'),
    confirmText: t('logs.abort'),
    danger: true
  });
  if (!confirmed) return;

  abortingActiveRequests.set(id, Number(button.dataset.abortStart) || 0);
  button.disabled = true;
  button.textContent = (typeof t === 'function' ? t('logs.aborting') : '中断中') || '中断中';

  try {
    const { payload } = await fetchAPIWithAuthRaw(`/admin/active-requests/${encodeURIComponent(id)}/abort`, { method: 'POST' });
    if (!payload.success) throw new Error(payload.error || t('logs.abortFailed'));
  } catch (e) {
    // 中断没打出去就恢复按钮，否则这一行会永远卡在「中断中」
    abortingActiveRequests.delete(id);
    window.showError(e.message || t('logs.abortFailed'));
  }
}

// ✅ 动态计算列数（避免硬编码维护成本）
function getTableColspan() {
  const table = document.getElementById('tbody')?.closest('table')
    || document.querySelector('.logs-table');
  const headerCells = table ? table.querySelectorAll('thead th') : [];
  const visibleCount = Array.from(headerCells).filter(cell => !window.getComputedStyle || window.getComputedStyle(cell).display !== 'none').length;
  return visibleCount || 16; // fallback到16列（日志页默认列数）
}

function formatCacheUtilRate(inputTokens, cacheReadTokens, cacheCreationTokens) {
  const rate = window.calculateCacheHitRate(inputTokens, cacheReadTokens, cacheCreationTokens);
  if (rate === null) return '';
  return `<span class="token-metric-value" style="color: ${window.getCacheHitRateColor(rate)};">${window.formatPercent(rate)}</span>`;
}

// buildCacheCreationDisplay 渲染缓存建列，分桶角标按实际数据判定。
// 上游给了 5m/1h 明细就显示，不看模型名或协议——走 codex 协议的 gpt 模型同样
// 会上报分桶，用模型名判断会把这些真实分桶吞掉。
function buildCacheCreationDisplay(entry) {
  const total = entry.cache_creation_input_tokens || 0;
  if (total <= 0) return '';

  const cache5m = entry.cache_5m_input_tokens || 0;
  const cache1h = entry.cache_1h_input_tokens || 0;
  const cache30m = entry.cache_30m_input_tokens || 0;
  const cache12h = entry.cache_12h_input_tokens || 0;

  let badge = '';
  if (cache30m > 0 || cache12h > 0) {
    const labels = [];
    if (cache30m > 0) labels.push('30m');
    if (cache12h > 0) labels.push('12h');
    badge = ` <sup>${labels.join('+')}</sup>`;
  } else if (cache5m > 0 && cache1h === 0) {
    badge = ' <sup style="color: var(--primary-500); font-size: 0.75em; font-weight: 600;">5m</sup>';
  } else if (cache1h > 0 && cache5m === 0) {
    badge = ' <sup style="color: var(--warning-600); font-size: 0.75em; font-weight: 600;">1h</sup>';
  } else if (cache5m > 0 && cache1h > 0) {
    badge = ' <sup style="color: var(--primary-500); font-size: 0.75em; font-weight: 600;">5m</sup><sup style="color: var(--warning-600); font-size: 0.75em; font-weight: 600;">+1h</sup>';
  }
  return `<span class="token-metric-value token-type--cache-create" title="${total.toLocaleString()}">${window.formatNumber(total)}${badge}</span>`;
}

// 状态码配色唯一入口：2xx 成功；429 限流与 499 客户端取消属可预期的告警；
// 其余 4xx 与 5xx 为错误。进行中请求由 buildActiveRequestStatusHtml 以 status-pending 展示。
function getLogStatusClass(statusCode) {
  const code = Number(statusCode);
  if (code >= 200 && code < 300) return 'status-success';
  if (code === 429 || code === 499) return 'status-warning';
  return 'status-error';
}

// 加载/空/错误占位行：模板内的 data-i18n 不在页面初次翻译范围内，渲染后需补翻译
function renderLogsStateRow(templateId) {
  const tbody = document.getElementById('tbody');
  const row = TemplateEngine.render(templateId, { colspan: getTableColspan() });
  tbody.innerHTML = '';
  if (!row) return;
  tbody.appendChild(row);
  window.i18n?.translatePage?.();
}

function renderLogsLoading() {
  displayedLogs = null;
  renderLogsStateRow('tpl-log-loading');
}

function renderLogsError() {
  displayedLogs = null;
  renderLogsStateRow('tpl-log-error');
}

let displayedLogs = null;

function renderLogs(data) {
  displayedLogs = data;
  const tbody = document.getElementById('tbody');
  const logMobileLabels = getLogMobileLabels();

  if (data.length === 0) {
    renderLogsStateRow('tpl-log-empty');
    return;
  }

  // 性能优化：直接拼接 HTML 字符串，避免逐行调用 TemplateEngine.render
  const htmlParts = new Array(data.length);

  for (let i = 0; i < data.length; i++) {
    const entry = data[i];
    // === 预处理数据：构建复杂HTML片段 ===

    // 0. 客户端IP显示（掩码处理，hover显示完整IP）
    const clientIPDisplay = entry.client_ip ?
      `<span title="${escapeHtml(entry.client_ip)}">${escapeHtml(maskIP(entry.client_ip))}</span>` :
      '<span style="color: var(--neutral-400);">-</span>';

    // 0.5. API访问令牌描述
    const tokenDescDisplay = buildLogTokenDescDisplay(entry.auth_token_description);

    // 1. 渠道信息显示（鼠标移上去时显示URL）
    const configDisplay = buildLogChannelDisplay(entry);

    // 2. 状态码样式
    const statusClass = getLogStatusClass(entry.status_code);

    // 3. 模型显示（支持重定向与思考等级角标）
    const modelDisplay = buildLogModelDisplay(entry.model, entry.actual_model, entry.response_model, entry.thinking_effort, entry.reasoning_tokens, reasoningClientEffort(entry));

    // 4. 响应时间显示(流式/非流式)
    const hasDuration = entry.duration !== undefined && entry.duration !== null;
    const durationDisplay = hasDuration ?
      buildDurationTimingHtml(entry.duration, entry.duration.toFixed(2)) :
      '<span style="color: var(--neutral-500);">-</span>';

    const streamFlag = getStreamFlagHtml(entry.is_streaming);

    let responseTimingDisplay;
    if (entry.is_streaming) {
      const hasFirstByte = entry.first_byte_time !== undefined && entry.first_byte_time !== null;
      const firstByteDisplay = hasFirstByte ?
        buildFirstByteTimingHtml(entry.first_byte_time, entry.first_byte_time.toFixed(2)) :
        '<span class="log-timing-first-byte" style="color: var(--neutral-500);">-</span>';
      responseTimingDisplay = `<span class="log-timing-pair">${firstByteDisplay}${buildTimingSeparatorHtml()}${durationDisplay}</span>${streamFlag}`;
    } else {
      responseTimingDisplay = `<span class="log-timing-pair">${durationDisplay}</span>${streamFlag}`;
    }

    const logSpeed = calculateLogSpeed(entry);
    const speedDisplay = logSpeed === null
      ? ''
      : `<span class="token-metric-value" style="color: ${window.getSpeedColor(logSpeed)};">${logSpeed.toFixed(1)}</span>`;

    // 5. API Key显示(含按钮组)
    let apiKeyDisplay = '';
    if (entry.api_key_used && entry.channel_id && entry.model) {
      const sc = entry.status_code || 0;
      const showTestBtn = sc !== 200;
      const showDeleteBtn = sc === 401 || sc === 403;
      const attr = (value) => escapeHtml(value || '');
      const keyHashAttr = attr(entry.api_key_hash);

      const testBtnIcon = `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" xmlns="http://www.w3.org/2000/svg" aria-hidden="true" focusable="false"><path d="M13 2L4 14H11L9 22L20 10H13L13 2Z" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/></svg>`;
      const deleteBtnIcon = `<svg width="14" height="14" viewBox="0 0 24 24" fill="none" xmlns="http://www.w3.org/2000/svg" aria-hidden="true" focusable="false"><path d="M3 6H21" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><path d="M8 6V4H16V6" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/><path d="M19 6L18 20H6L5 6" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"/><path d="M10 11V17" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/><path d="M14 11V17" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"/></svg>`;
      let buttons = '';
      if (showTestBtn) {
        buttons += `<button class="test-key-btn" data-action="test" data-channel-id="${entry.channel_id}" data-channel-name="${attr(entry.channel_name)}" data-api-key="${attr(entry.api_key_used)}" data-api-key-hash="${keyHashAttr}" data-model="${attr(entry.model)}" data-client-protocol="${attr(entry.client_protocol)}" title="${attr(t('logs.testKeyAction'))}">${testBtnIcon}</button>`;
      }
      if (showDeleteBtn) {
        buttons += `<button class="test-key-btn" style="color: var(--error-600);" data-action="delete" data-channel-id="${entry.channel_id}" data-channel-name="${attr(entry.channel_name)}" data-api-key="${attr(entry.api_key_used)}" data-api-key-hash="${keyHashAttr}" title="${attr(t('logs.deleteKeyAction'))}">${deleteBtnIcon}</button>`;
      }

      apiKeyDisplay = `<div class="logs-api-key-group"><code class="logs-api-key-text logs-mono-text">${escapeHtml(entry.api_key_used)}</code><span class="logs-api-key-actions">${buttons}</span></div>`;
    } else if (entry.api_key_used) {
      apiKeyDisplay = `<code class="logs-api-key-text logs-mono-text">${escapeHtml(entry.api_key_used)}</code>`;
    } else {
      apiKeyDisplay = '<span style="color: var(--neutral-500);">-</span>';
    }

    // 6. Token统计显示(0值为空)：与其他页面一致用 K/M 缩写，精确值放 title
    const tokenValue = (value, type, estimated = false) => {
      if (value === undefined || value === null || value === 0) return '';
      const title = estimated ? `${value.toLocaleString()} · ${t('logs.tokenEstimateTooltip')}` : value.toLocaleString();
      return `<span class="token-metric-value${type ? ` token-type--${type}` : ''}" title="${escapeHtml(title)}">${estimated ? '≈' : ''}${window.formatNumber(value)}</span>`;
    };
    const displayedUsage = entry.usage_estimate || entry;
    const inputTokensDisplay = tokenValue(displayedUsage.input_tokens, '', Boolean(entry.usage_estimate));
    const outputTokensDisplay = tokenValue(displayedUsage.output_tokens, '', Boolean(entry.usage_estimate));
    const cacheReadDisplay = tokenValue(entry.cache_read_input_tokens, 'cache-read');

    // 缓存建列
    const cacheCreationDisplay = buildCacheCreationDisplay(entry);

    // 7. 成本显示
    const costInfo = getLogCostInfo(entry);
    const costDisplay = buildLogCostDisplay(entry, costInfo);
    const costTitle = buildLogCostTooltip(entry, costInfo);
    const costTitleAttr = costTitle ? ` title="${escapeHtml(costTitle)}"` : '';
    const cacheUtilDisplay = formatCacheUtilRate(
      entry.input_tokens,
      entry.cache_read_input_tokens,
      entry.cache_creation_input_tokens
    );
    const messageContent = buildLogMessageContent(entry);

    // === 直接拼接行 HTML ===
    htmlParts[i] = `<tr class="mobile-card-row logs-table-row">
          <td class="logs-col-time" data-mobile-label="${logMobileLabels.time}" style="white-space: nowrap;">${formatTime(entry.time)}</td>
          <td class="logs-col-ip logs-mono-text" data-mobile-label="${logMobileLabels.ip}" style="white-space: nowrap;">${clientIPDisplay}</td>
          <td class="logs-col-token-desc" data-mobile-label="${logMobileLabels.tokenDesc}" style="white-space: nowrap;">${tokenDescDisplay}</td>
          <td class="logs-col-api-key" data-mobile-label="${logMobileLabels.apiKey}" style="text-align: center; white-space: nowrap;">${apiKeyDisplay}</td>
          <td class="logs-col-channel" data-mobile-label="${logMobileLabels.channel}" style="text-align: left;">${configDisplay}</td>
          <td class="logs-col-model" data-mobile-label="${logMobileLabels.model}">${modelDisplay}</td>
          <td class="logs-col-status" data-mobile-label="${logMobileLabels.status}"><span class="${statusClass}">${entry.status_code}</span></td>
          <td class="logs-col-timing" data-mobile-label="${logMobileLabels.timing}" style="text-align: right; white-space: nowrap;">${responseTimingDisplay}</td>
          <td class="logs-col-speed${speedDisplay ? '' : ' mobile-empty-cell'}" data-mobile-label="${logMobileLabels.speed}" style="text-align: right; white-space: nowrap;">${speedDisplay}</td>
          <td class="logs-col-input${inputTokensDisplay ? '' : ' mobile-empty-cell'}" data-mobile-label="${logMobileLabels.input}" style="text-align: right; white-space: nowrap;">${inputTokensDisplay}</td>
          <td class="logs-col-output${outputTokensDisplay ? '' : ' mobile-empty-cell'}" data-mobile-label="${logMobileLabels.output}" style="text-align: right; white-space: nowrap;">${outputTokensDisplay}</td>
          <td class="logs-col-cache-read${cacheReadDisplay ? '' : ' mobile-empty-cell'}" data-mobile-label="${logMobileLabels.cacheRead}" style="text-align: right; white-space: nowrap;">${cacheReadDisplay}</td>
          <td class="logs-col-cache-write${cacheCreationDisplay ? '' : ' mobile-empty-cell'}" data-mobile-label="${logMobileLabels.cacheWrite}" style="text-align: right; white-space: nowrap;">${cacheCreationDisplay}</td>
          <td class="logs-col-cache-util${cacheUtilDisplay ? '' : ' mobile-empty-cell'}" data-mobile-label="${logMobileLabels.cacheUtil}" style="text-align: right; white-space: nowrap;">${cacheUtilDisplay}</td>
          <td class="logs-col-cost${costDisplay ? '' : ' mobile-empty-cell'}" data-mobile-label="${logMobileLabels.cost}"${costTitleAttr} style="text-align: right; white-space: nowrap;">${costDisplay}</td>
          <td class="logs-col-message${messageContent ? '' : ' mobile-empty-cell'}" data-mobile-label="${logMobileLabels.message}">${messageContent}</td>
        </tr>`;
  }

  // 一次性替换 tbody 内容
  tbody.innerHTML = htmlParts.join('');
}

function updatePagination() {
  // 更新页码显示（只更新底部分页）
  const currentPage2El = document.getElementById('logs_current_page2');
  const totalPages2El = document.getElementById('logs_total_pages2');
  const first2El = document.getElementById('logs_first2');
  const prev2El = document.getElementById('logs_prev2');
  const next2El = document.getElementById('logs_next2');
  const last2El = document.getElementById('logs_last2');
  const jumpPageInput = document.getElementById('logs_jump_page');

  if (currentPage2El) currentPage2El.textContent = currentLogsPage;
  if (totalPages2El) totalPages2El.textContent = totalLogsPages;

  // 更新跳转输入框的max属性
  if (jumpPageInput) {
    jumpPageInput.max = totalLogsPages;
    jumpPageInput.placeholder = `1-${totalLogsPages}`;
  }

  // 更新按钮状态（只更新底部分页）
  const prevDisabled = currentLogsPage <= 1;
  const nextDisabled = currentLogsPage >= totalLogsPages;

  if (first2El) first2El.disabled = prevDisabled;
  if (prev2El) prev2El.disabled = prevDisabled;
  if (next2El) next2El.disabled = nextDisabled;
  if (last2El) last2El.disabled = nextDisabled;
}

function firstLogsPage() {
  if (currentLogsPage > 1) {
    currentLogsPage = 1;
    load();
  }
}

function prevLogsPage() {
  if (currentLogsPage > 1) {
    currentLogsPage--;
    load();
  }
}

function nextLogsPage() {
  if (currentLogsPage < totalLogsPages) {
    currentLogsPage++;
    load();
  }
}

function lastLogsPage() {
  if (currentLogsPage < totalLogsPages) {
    currentLogsPage = totalLogsPages;
    load();
  }
}

function jumpToPage() {
  const jumpPageInput = document.getElementById('logs_jump_page');
  if (!jumpPageInput) return;

  const targetPage = parseInt(jumpPageInput.value);

  // 输入验证
  if (isNaN(targetPage) || targetPage < 1 || targetPage > totalLogsPages) {
    jumpPageInput.value = ''; // 清空无效输入
    if (window.showError) {
      try {
        window.showError(t('logs.invalidPage', { max: totalLogsPages }));
      } catch (_) { }
    }
    return;
  }

  // 跳转到目标页
  if (targetPage !== currentLogsPage) {
    currentLogsPage = targetPage;
    load();
  }

  // 清空输入框
  jumpPageInput.value = '';
}

function applyFilter() {
  currentLogsPage = 1;
  totalLogsPages = 1;

  window.persistFilterState({
    key: LOGS_FILTER_KEY,
    values: getLogsFilters(),
    search: location.search,
    pathname: location.pathname,
    fields: LOGS_FILTER_FIELDS,
    preserveExistingParams: true
  });
  load();
}

function getDefaultLogsFilters() {
  if (window.FilterState && typeof window.FilterState.restore === 'function') {
    return window.FilterState.restore({
      search: '',
      savedFilters: null,
      fields: LOGS_FILTER_FIELDS
    });
  }

  return LOGS_FILTER_FIELDS.reduce((values, field) => {
    values[field.key] = Object.prototype.hasOwnProperty.call(field, 'defaultValue')
      ? field.defaultValue
      : '';
    return values;
  }, {});
}

async function resetLogsFilters() {
  const defaults = getDefaultLogsFilters();

  currentLogsCustomTimeRange = null;
  currentLogsPage = 1;
  totalLogsPages = 1;
  rememberExactLogsFilters({
    ...defaults,
    channelNameExact: false,
    modelExact: false
  });

  applyLogsFilterValues(defaults);
  await loadLogsFilterOptions(defaults.range || 'today');
  syncLogSourceVisibility();

  window.persistFilterState({
    key: LOGS_FILTER_KEY,
    values: getLogsFilters(),
    search: location.search,
    pathname: location.pathname,
    fields: LOGS_FILTER_FIELDS,
    preserveExistingParams: true,
    historyMethod: 'replaceState'
  });
  load();
}

function applyLogsFilterValues(filters) {
  window.applyFilterControlValues(filters, {
    range: 'f_hours',
    clientProtocol: 'f_client_protocol',
    logSource: 'f_log_source',
    authToken: 'f_auth_token'
  });

  // 渠道名通过 combobox 恢复
  if (logsChannelNameCombobox && filters.channelName !== undefined) {
    logsChannelNameCombobox.setValue(filters.channelName || '', filters.channelName || t('stats.allChannels'));
  }

  // 模型通过 combobox 恢复
  if (logsModelCombobox && filters.model !== undefined) {
    logsModelCombobox.setValue(filters.model || '', filters.model || t('trend.allModels'));
  }

  if (logsStatusCombobox && filters.status !== undefined) {
    logsStatusCombobox.setValue(filters.status || '', filters.status || t('logs.allStatusCodes'));
  }

}

function getLogSourceFilterElements() {
  const select = document.getElementById('f_log_source');
  if (!select) {
    return { group: null, select: null };
  }

  let group = null;
  if (typeof select.closest === 'function') {
    group = select.closest('.filter-group');
  }
  if (!group) {
    group = select.parentElement || null;
  }

  return { group, select };
}

function syncLogSourceVisibility() {
  const { group, select } = getLogSourceFilterElements();
  if (!group || !select) return false;

  if (window.isAPITokenRole()) {
    group.hidden = true;
    select.value = 'proxy';
    return false;
  }

  group.hidden = false;
  return true;
}

async function loadLogsFilterOptions(range) {
  try {
    const params = new URLSearchParams();
    const r = range || document.getElementById('f_hours')?.value || 'today';
    appendLogsTimeRangeParams(params, { range: r });
    const resp = await fetchDataWithAuth('/dashboard/models?' + params.toString()) || {};
    const rawModels = Array.isArray(resp.models) ? resp.models : [];
    const rawChannels = Array.isArray(resp.channels) ? resp.channels : [];
    const rawStatusCodes = Array.isArray(resp.status_codes) ? resp.status_codes : [];

    window.availableLogsModels = [...new Set(rawModels)];
    window.logsChannels = rawChannels;
    window.availableLogsStatusCodes = [...new Set(rawStatusCodes
      .map(Number)
      .filter(code => Number.isInteger(code) && code >= 100 && code <= 999))];
    if (logsChannelNameCombobox) logsChannelNameCombobox.refresh();
    if (logsModelCombobox) logsModelCombobox.refresh();
    if (logsStatusCombobox) logsStatusCombobox.refresh();
  } catch (error) {
    console.error('加载日志筛选选项失败:', error);
  }
}

// 从日志/活跃请求数据中提取渠道名与请求模型，去重合并进筛选下拉。
// 根因：/dashboard/models 的 distinct 查询滞后于刚落库或进行中的请求，
// 导致列表里能看到的渠道/模型在下拉里缺失，必须刷新页面才更新。
// 此处做到“所见即可筛选”，无需刷新。
function mergeLogsFilterOptions(entries) {
  if (!Array.isArray(entries) || entries.length === 0) return;

  const channels = Array.isArray(window.logsChannels) ? window.logsChannels : [];
  const knownNames = new Set(channels.map(ch => ch && ch.name).filter(Boolean));
  const models = Array.isArray(window.availableLogsModels) ? window.availableLogsModels : [];
  const knownModels = new Set(models);
  const statusCodes = Array.isArray(window.availableLogsStatusCodes) ? window.availableLogsStatusCodes : [];
  const knownStatusCodes = new Set(statusCodes);
  let changed = false;

  for (const entry of entries) {
    const name = String(entry?.channel_name || '').trim();
    if (name && !knownNames.has(name)) {
      knownNames.add(name);
      channels.push({ id: Number(entry?.channel_id) || 0, name });
      changed = true;
    }
    const model = String(entry?.model || '').trim();
    if (model && !knownModels.has(model)) {
      knownModels.add(model);
      models.push(model);
      changed = true;
    }
    const statusCode = Number(entry?.status_code);
    if (Number.isInteger(statusCode) && statusCode >= 100 && statusCode <= 999 && !knownStatusCodes.has(statusCode)) {
      knownStatusCodes.add(statusCode);
      statusCodes.push(statusCode);
      changed = true;
    }
  }

  if (!changed) return;
  window.logsChannels = channels;
  window.availableLogsModels = models;
  window.availableLogsStatusCodes = statusCodes.sort((a, b) => a - b);
  if (logsChannelNameCombobox) logsChannelNameCombobox.refresh();
  if (logsModelCombobox) logsModelCombobox.refresh();
  if (logsStatusCombobox) logsStatusCombobox.refresh();
}

function initLogsChannelNameCombobox(initialValue) {
  if (typeof window.createSearchableCombobox !== 'function') return;
  if (!document.getElementById('f_name')) return;
  logsChannelNameCombobox = window.createSearchableCombobox({
    inputId: 'f_name',
    dropdownId: 'f_name_dropdown',
    attachMode: true,
    initialValue: initialValue || '',
    initialLabel: initialValue || t('stats.allChannels'),
    allowCustomInput: true,
    commitEmptyAsFirst: true,
    getOptions: () => [
      { value: '', label: t('stats.allChannels') },
      ...(window.logsChannels || []).map(ch => ({ value: ch.name, label: ch.name }))
    ],
    onSelect: () => {
      applyFilter();
    }
  });
}

function initLogsModelCombobox(initialValue) {
  if (typeof window.createSearchableCombobox !== 'function') return;
  if (!document.getElementById('f_model')) return;
  logsModelCombobox = window.createSearchableCombobox({
    inputId: 'f_model',
    dropdownId: 'f_model_dropdown',
    attachMode: true,
    initialValue: initialValue || '',
    initialLabel: initialValue || t('trend.allModels'),
    allowCustomInput: true,
    commitEmptyAsFirst: true,
    getOptions: () => [
      { value: '', label: t('trend.allModels') },
      ...(window.availableLogsModels || []).map(m => ({ value: m, label: m }))
    ],
    onSelect: () => {
      applyFilter();
    }
  });
}

function initLogsStatusCombobox(initialValue) {
  if (typeof window.createSearchableCombobox !== 'function') return;
  if (!document.getElementById('f_status')) return;
  logsStatusCombobox = window.createSearchableCombobox({
    inputId: 'f_status',
    dropdownId: 'f_status_dropdown',
    attachMode: true,
    initialValue: initialValue || '',
    initialLabel: initialValue || t('logs.allStatusCodes'),
    commitEmptyAsFirst: true,
    getOptions: () => [
      { value: '', label: t('logs.allStatusCodes') },
      ...(window.availableLogsStatusCodes || []).map(code => ({ value: String(code), label: String(code) }))
    ],
    onSelect: () => {
      applyFilter();
    }
  });
}

async function initFilters(restoredFilters, preloaded) {
  const range = restoredFilters.range || 'today';
  const authToken = restoredFilters.authToken || '';

  window.initSavedDateRangeFilter({
    selectId: 'f_hours',
    defaultValue: 'today',
    restoredValue: range,
    includeCustom: true,
    customRange: currentLogsCustomTimeRange,
    customPickerContainerId: 'f_hours_custom_range_host',
    onChange: async (nextRange, customRange) => {
      if (nextRange === 'custom') {
        currentLogsCustomTimeRange = normalizeLogsCustomTimeRange(customRange);
      } else {
        currentLogsCustomTimeRange = null;
      }
      currentLogsPage = 1;
      totalLogsPages = 1;
      await loadLogsFilterOptions(nextRange);
      applyFilter();
    }
  });

  initLogsChannelNameCombobox(restoredFilters.channelName || '');
  initLogsModelCombobox(restoredFilters.model || '');
  initLogsStatusCombobox(restoredFilters.status || '');
  applyLogsFilterValues(restoredFilters);
  const clientProtocolSelect = document.getElementById('f_client_protocol');
  if (clientProtocolSelect) {
    clientProtocolSelect.addEventListener('change', applyFilter);
  }
  syncLogSourceVisibility();
  const [tokens] = await Promise.all([
    window.initAuthTokenFilter({
      selectId: 'f_auth_token',
      value: authToken,
      onChange: () => {
        window.persistFilterState({
          key: LOGS_FILTER_KEY,
          getValues: getLogsFilters
        });
        currentLogsPage = 1;
        load();
      },
      ...(preloaded ? { preloadedTokens: preloaded.authTokens } : {})
    }),
    preloaded ? Promise.resolve() : loadLogsFilterOptions(range)
  ]);
  authTokens = tokens;

  // 事件监听
  document.getElementById('btn_filter').addEventListener('click', applyFilter);
  document.getElementById('btn_clear_filters')?.addEventListener('click', resetLogsFilters);
  document.getElementById('f_log_source')?.addEventListener('change', applyFilter);

  window.bindFilterApplyInputs({
    apply: applyFilter,
    debounceInputIds: [],
    enterInputIds: ['f_hours', 'f_client_protocol', 'f_auth_token', 'f_log_source']
  });
}

function initLogsPageActions() {
  if (typeof window.initDelegatedActions === 'function') {
    window.initDelegatedActions({
      boundKey: 'logsPageActionsBound',
      click: {
        'first-logs-page': () => firstLogsPage(),
        'prev-logs-page': () => prevLogsPage(),
        'next-logs-page': () => nextLogsPage(),
        'last-logs-page': () => lastLogsPage(),
        'retry-logs-load': () => load(),
        'close-test-key-modal': () => closeTestKeyModal(),
        'close-debug-log-modal': () => closeDebugLogModal(),
        'run-key-test': () => runKeyTest(),
        'toggle-col-menu': () => toggleColMenu(),
        'toggle-response': (actionTarget) => {
          const responseTarget = actionTarget.dataset.responseTarget;
          if (responseTarget && typeof window.toggleResponse === 'function') {
            window.toggleResponse(responseTarget);
          }
        }
      }
    });
  }

  const jumpPageInput = document.getElementById('logs_jump_page');
  if (jumpPageInput && !jumpPageInput.dataset.bound) {
    jumpPageInput.addEventListener('keydown', (event) => {
      if (event.key === 'Enter') {
        jumpToPage();
      }
    });
    jumpPageInput.dataset.bound = '1';
  }
}

// 性能优化：避免 toLocaleString 的开销，使用手动格式化
function formatTime(timeStr) {
  try {
    const ts = toUnixMs(timeStr);
    if (!ts) return '-';

    const d = new Date(ts);
    if (isNaN(d.getTime()) || d.getFullYear() < 2020) {
      return '-';
    }

    // 手动格式化：MM-DD HH:mm:ss
    const M = String(d.getMonth() + 1).padStart(2, '0');
    const D = String(d.getDate()).padStart(2, '0');
    const h = String(d.getHours()).padStart(2, '0');
    const m = String(d.getMinutes()).padStart(2, '0');
    const s = String(d.getSeconds()).padStart(2, '0');
    return `${M}-${D} ${h}:${m}:${s}`;
  } catch (e) {
    return '-';
  }
}

const apiKeyHashCache = new Map();

function maskKeyForCompare(key) {
  if (!key) return '';
  if (key.length <= 6) return '****';
  return `${key.slice(0, 3)}.${key.slice(-3)}`;
}

function findKeyIndexCandidatesByMaskedKey(apiKeys, maskedKey) {
  if (!maskedKey || !apiKeys || !apiKeys.length) return [];
  const target = maskedKey.trim();
  const candidates = [];

  for (const k of apiKeys) {
    const rawKey = (k && (k.api_key || k.key)) || '';
    if (maskKeyForCompare(rawKey) !== target) continue;
    if (k && typeof k.key_index === 'number') {
      candidates.push(k.key_index);
    }
  }

  return candidates;
}

function findUniqueKeyIndexByMaskedKey(apiKeys, maskedKey) {
  const candidates = findKeyIndexCandidatesByMaskedKey(apiKeys, maskedKey);
  if (candidates.length !== 1) {
    return { keyIndex: null, matchCount: candidates.length };
  }

  return { keyIndex: candidates[0], matchCount: 1 };
}

async function sha256Hex(value) {
  if (!value) return '';
  const key = `sha256:${value}`;
  if (apiKeyHashCache.has(key)) {
    return apiKeyHashCache.get(key);
  }

  const canHash = typeof crypto !== 'undefined' && crypto.subtle && typeof TextEncoder !== 'undefined';
  if (!canHash) return '';

  try {
    const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(value));
    const hex = Array.from(new Uint8Array(digest))
      .map(b => b.toString(16).padStart(2, '0'))
      .join('');
    apiKeyHashCache.set(key, hex);
    return hex;
  } catch (err) {
    console.warn('计算 API Key 哈希失败，将回退掩码匹配:', err);
    return '';
  }
}

async function findUniqueKeyIndexByHash(apiKeys, apiKeyHash) {
  if (!apiKeyHash || !apiKeys || !apiKeys.length) {
    return { keyIndex: null, matchCount: 0 };
  }

  const target = apiKeyHash.trim().toLowerCase();
  const candidates = [];

  for (const k of apiKeys) {
    const rawKey = (k && (k.api_key || k.key)) || '';
    if (!rawKey) continue;
    const hashed = await sha256Hex(rawKey);
    if (!hashed || hashed !== target) continue;
    if (k && typeof k.key_index === 'number') {
      candidates.push(k.key_index);
    }
  }

  if (candidates.length !== 1) {
    return { keyIndex: null, matchCount: candidates.length };
  }
  return { keyIndex: candidates[0], matchCount: 1 };
}

async function resolveKeyIndexForLogEntry(apiKeys, maskedKey, apiKeyHash) {
  if (apiKeyHash) {
    const byHash = await findUniqueKeyIndexByHash(apiKeys, apiKeyHash);
    if (byHash.keyIndex !== null || byHash.matchCount > 1) {
      return { ...byHash, method: 'hash' };
    }
  }

  const byMask = findUniqueKeyIndexByMaskedKey(apiKeys, maskedKey);
  return { ...byMask, method: 'mask' };
}

function updateTestKeyIndexInfo(text) {
  const el = document.getElementById('testKeyIndexInfo');
  if (el) el.textContent = text || '';
}

// 注销功能（已由 ui.js 的 onLogout 统一处理）

// localStorage key for logs page filters
const LOGS_FILTER_KEY = 'logs.filters';
const LOGS_FILTER_FIELDS = [
  { key: 'range', queryKeys: ['range'], defaultValue: 'today' },
  {
    key: 'customStartTime',
    queryKeys: ['start_time'],
    defaultValue: '',
    includeInQuery(value, values) {
      return values?.range === 'custom' && Boolean(value);
    },
    includeInRequest() {
      return false;
    }
  },
  {
    key: 'customEndTime',
    queryKeys: ['end_time'],
    defaultValue: '',
    includeInQuery(value, values) {
      return values?.range === 'custom' && Boolean(value);
    },
    includeInRequest() {
      return false;
    }
  },
  { key: 'clientProtocol', queryKeys: ['client_protocol'], defaultValue: '' },
  {
    key: 'channelName',
    queryKeys: ['channel_name', 'channel_name_like'],
    paramKey: getLogsChannelNameFilterKey,
    requestKey: getLogsChannelNameFilterKey,
    defaultValue: ''
  },
  {
    key: 'model',
    queryKeys: ['model', 'model_like'],
    paramKey: getLogsModelFilterKey,
    requestKey: getLogsModelFilterKey,
    defaultValue: ''
  },
  { key: 'logSource', queryKeys: ['log_source'], requestKey: 'log_source', defaultValue: 'proxy' },
  { key: 'status', queryKeys: ['status_code'], defaultValue: '' },
  { key: 'authToken', queryKeys: ['auth_token_id'], defaultValue: '' }
];

function getLogsFilters() {
  const { group: logSourceGroup, select: logSourceSelect } = getLogSourceFilterElements();
  const logSource = !logSourceSelect || (logSourceGroup && logSourceGroup.hidden)
    ? 'proxy'
    : (logSourceSelect.value || 'proxy').trim();
  const model = logsModelCombobox ? logsModelCombobox.getValue() : (document.getElementById('f_model')?.value || '').trim();
  const channelName = logsChannelNameCombobox ? logsChannelNameCombobox.getValue() : (document.getElementById('f_name')?.value || '').trim();
  const status = logsStatusCombobox ? logsStatusCombobox.getValue() : (document.getElementById('f_status')?.value || '').trim();
  const baseValues = window.readFilterControlValues({
    range: { id: 'f_hours', defaultValue: 'today', trim: true },
    clientProtocol: { id: 'f_client_protocol', trim: true },
    authToken: { id: 'f_auth_token', trim: true }
  });
  const hasCustomRange = baseValues.range === 'custom' && currentLogsCustomTimeRange;

  return {
    ...baseValues,
    customStartTime: hasCustomRange ? String(currentLogsCustomTimeRange.startMs) : '',
    customEndTime: hasCustomRange ? String(currentLogsCustomTimeRange.endMs) : '',
    model,
    status,
    modelExact: isExactLogsModelFilter(model),
    channelName,
    channelNameExact: isExactLogsChannelNameFilter(channelName),
    logSource
  };
}

function buildLogsRequestParams() {
  const params = window.FilterQuery.buildRequestParams(getLogsFilters(), LOGS_FILTER_FIELDS, {
    baseParams: {
      limit: logsPageSize.toString(),
      offset: ((currentLogsPage - 1) * logsPageSize).toString()
    }
  });
  appendLogsTimeRangeParams(params, getLogsFilters());
  return params;
}

// 页面初始化
window.initPageBootstrap({
  topbarKey: 'logs',
  run: async () => {
  initLogsPageActions();
  applyColVisibility();
  logsNarrowDesktopQuery?.addEventListener('change', () => {
    applyColVisibility();
    renderColToggleMenu();
  });
  document.addEventListener('click', closeColMenuOnClickOutside);

  // 优先从 URL 读取，其次从 localStorage 恢复，默认 all
  const u = new URLSearchParams(location.search);
  const hasUrlParams = u.toString().length > 0;
  const savedFilters = window.FilterState.load(LOGS_FILTER_KEY);
  const restoredFilters = window.FilterState.restore({
    search: location.search,
    savedFilters,
    fields: LOGS_FILTER_FIELDS
  });
  currentLogsCustomTimeRange = restoredFilters.range === 'custom'
    ? normalizeLogsCustomTimeRange(restoredFilters)
    : null;
  if (restoredFilters.range === 'custom' && !currentLogsCustomTimeRange) {
    restoredFilters.range = 'today';
  }
  rememberExactLogsFilters({
    ...restoredFilters,
    channelNameExact: !hasUrlParams && savedFilters?.channelNameExact === true,
    modelExact: !hasUrlParams && savedFilters?.modelExact === true
  }, hasUrlParams ? u : null);
  // 构造 bootstrap 请求参数（和 loadLogsFilterOptions 一致）
  const bootstrapParams = new URLSearchParams();
  appendLogsTimeRangeParams(bootstrapParams, { range: restoredFilters.range || 'today' });

  // Wave 1：bootstrap 合并页面初始化请求
  const bootstrap = await fetchDataWithAuth('/dashboard/logs/bootstrap?' + bootstrapParams.toString()).catch(() => null);

  // 从 bootstrap 数据应用设置（bootstrap 失败时各字段回退到原有 fetch 路径）
  if (bootstrap) {
    if (bootstrap.channel_test_content) {
      logsDefaultTestContent = firstConfiguredLogsTestContent(bootstrap.channel_test_content);
    }
    const clickAction = String(bootstrap.log_channel_click_action || '').trim().toLowerCase();
    logChannelClickAction = clickAction === 'navigate' ? 'navigate' : 'edit';
    window.availableLogsModels = [...new Set(bootstrap.models || [])];
    window.logsChannels = bootstrap.channels || [];
    window.availableLogsStatusCodes = [...new Set((bootstrap.status_codes || [])
      .map(Number)
      .filter(code => Number.isInteger(code) && code >= 100 && code <= 999))];
    if (logsChannelNameCombobox) logsChannelNameCombobox.refresh();
    if (logsModelCombobox) logsModelCombobox.refresh();
    if (logsStatusCombobox) logsStatusCombobox.refresh();
  }

  // Wave 2：initFilters（有预加载则跳过内部 fetch）
  await initFilters(restoredFilters, bootstrap ? {
    authTokens: bootstrap.auth_tokens || []
  } : undefined);

  if (!hasUrlParams && savedFilters) {
    window.persistFilterState({
      values: getLogsFilters(),
      pathname: location.pathname,
      fields: LOGS_FILTER_FIELDS,
      historyMethod: 'replaceState'
    });
  }

  load();

  // 订阅 ui.js 的活动请求推送（全站唯一轮询源，可见性由 ui.js 统一管理）
  if (typeof window.onActiveRequestsData === 'function') {
    window.onActiveRequestsData(handleActiveRequestsData);
  }

  // ESC键关闭模态框
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') {
      const debugModal = document.getElementById('debugLogModal');
      if (debugModal && debugModal.classList.contains('show')) {
        closeDebugLogModal();
        return;
      }
      closeTestKeyModal();
    }
  });

  // 事件委托：处理日志表格中的按钮点击
  const tbody = document.getElementById('tbody');
  if (tbody) {
    tbody.addEventListener('click', (e) => {
      // 运行中请求手动中断
      const abortBtn = e.target.closest('.logs-abort-btn[data-abort-request-id]');
      if (abortBtn) {
        abortActiveRequest(abortBtn);
        return;
      }

      // 运行中请求 Debug log 查看
      const activeDebugLink = e.target.closest('.debug-log-link[data-active-request-id]');
      if (activeDebugLink) {
        const activeRequestId = parseInt(activeDebugLink.dataset.activeRequestId, 10);
        if (Number.isFinite(activeRequestId) && activeRequestId > 0) {
          showActiveDebugLogModal(activeRequestId);
        }
        return;
      }

      // Debug log 查看
      const debugLink = e.target.closest('.debug-log-link[data-log-id]');
      if (debugLink) {
        const logId = parseInt(debugLink.dataset.logId, 10);
        if (Number.isFinite(logId) && logId > 0) {
          showDebugLogModal(logId, Number(debugLink.dataset.privacyMaskNs));
        }
        return;
      }

      const channelBtn = e.target.closest('.channel-link[data-channel-id]');
      if (channelBtn) {
        const channelId = parseInt(channelBtn.dataset.channelId, 10);
        if (Number.isFinite(channelId) && channelId > 0) {
          if (logChannelClickAction === 'navigate') {
            window.location.href = `/web/channels.html?id=${channelId}#channel-${channelId}`;
          } else if (typeof openLogChannelEditor === 'function') {
            openLogChannelEditor(channelId);
          }
        }
        return;
      }

      const btn = e.target.closest('.test-key-btn[data-action]');
      if (!btn) return;

      const action = btn.dataset.action;
      const channelId = parseInt(btn.dataset.channelId);
      const channelName = btn.dataset.channelName || '';
      const apiKey = btn.dataset.apiKey || '';
      const apiKeyHash = btn.dataset.apiKeyHash || '';
      const model = btn.dataset.model || '';
      const clientProtocol = btn.dataset.clientProtocol || 'anthropic';

      if (action === 'test') {
        testKey(channelId, channelName, apiKey, model, apiKeyHash, clientProtocol);
      } else if (action === 'delete') {
        deleteKeyFromLog(channelId, channelName, apiKey, apiKeyHash);
      }
    });
  }
  }
});

// 处理 bfcache（后退/前进缓存）：页面从缓存恢复时重新加载筛选条件
window.addEventListener('pageshow', async function (event) {
  if (event.persisted) {
    // 页面从 bfcache 恢复，重新同步筛选器状态
    const savedFilters = window.FilterState.load(LOGS_FILTER_KEY);
    if (savedFilters) {
      const restoredFilters = window.FilterState.restore({
        search: '',
        savedFilters,
        fields: LOGS_FILTER_FIELDS
      });
      currentLogsCustomTimeRange = restoredFilters.range === 'custom'
        ? normalizeLogsCustomTimeRange(restoredFilters)
        : null;
      if (restoredFilters.range === 'custom' && !currentLogsCustomTimeRange) {
        restoredFilters.range = 'today';
      }
      rememberExactLogsFilters({
        ...restoredFilters,
        channelNameExact: savedFilters.channelNameExact === true,
        modelExact: savedFilters.modelExact === true
      });

      // 重新加载令牌列表并设置值
      authTokens = await window.loadAuthTokensIntoSelect('f_auth_token');
      if (restoredFilters.authToken) {
        document.getElementById('f_auth_token').value = restoredFilters.authToken;
      }

      document.getElementById('f_hours').value = restoredFilters.range || 'today';
      await loadLogsFilterOptions(restoredFilters.range || 'today');
      applyLogsFilterValues(restoredFilters);
      syncLogSourceVisibility();

      // 重新加载数据
      currentLogsPage = 1;
      load();
    }
  }
});

// ========== API Key 测试功能 ==========
let testingKeyData = null;

async function testKey(channelId, channelName, apiKey, model, apiKeyHash = '', clientProtocol = 'anthropic') {
  testingKeyData = {
    channelId,
    channelName,
    maskedApiKey: apiKey,
    apiKeyHash,
    originalModel: model,
    clientProtocol,
    keyIndex: null
  };

  // 填充模态框基本信息
  document.getElementById('testKeyChannelName').textContent = channelName;
  document.getElementById('testKeyDisplay').textContent = apiKey;
  document.getElementById('testKeyOriginalModel').textContent = model;

  // 重置状态
  resetTestKeyModal();
  updateTestKeyIndexInfo('');

  // 显示模态框
  document.getElementById('testKeyModal').classList.add('show');

  // 异步加载渠道配置以获取支持的模型列表 + Keys 用于 key_index 匹配
  try {
    const [channel, apiKeysRaw] = await Promise.all([
      fetchDataWithAuth(`/admin/channels/${channelId}`),
      fetchDataWithAuth(`/admin/channels/${channelId}/keys`)
    ]);
    const apiKeys = apiKeysRaw || [];

    const { keyIndex: matchedIndex, matchCount, method } = await resolveKeyIndexForLogEntry(apiKeys, apiKey, apiKeyHash);
    testingKeyData.keyIndex = matchedIndex;
    if (apiKeys.length > 0) {
      updateTestKeyIndexInfo(
        matchedIndex !== null
          ? method === 'hash'
            ? t('logs.testKeyMatchedHash', { index: matchedIndex + 1 })
            : t('logs.testKeyMatchedMask', { index: matchedIndex + 1 })
          : matchCount > 1
            ? method === 'hash'
              ? t('logs.testKeyAmbiguousHash', { count: matchCount })
              : t('logs.testKeyAmbiguousMask', { count: matchCount })
            : t('logs.testKeyNotMatched')
      );
    } else {
      updateTestKeyIndexInfo(t('logs.testKeyNoKeys'));
    }

    // 填充模型下拉列表
    const modelSelect = document.getElementById('testKeyModel');
    modelSelect.innerHTML = '';

    if (channel.models && channel.models.length > 0) {
      // channel.models 是 ModelEntry 对象数组，需访问 .model 属性
      channel.models.forEach(m => {
        const modelName = m.model || m; // 兼容字符串和对象
        const option = document.createElement('option');
        option.value = modelName;
        option.textContent = modelName;
        modelSelect.appendChild(option);
      });

      // 如果日志中的模型在支持列表中，则预选；否则选择第一个
      const modelNames = channel.models.map(m => m.model || m);
      if (modelNames.includes(model)) {
        modelSelect.value = model;
      } else {
        modelSelect.value = modelNames[0];
      }
    } else {
      // 没有配置模型，使用日志中的模型
      const option = document.createElement('option');
      option.value = model;
      option.textContent = model;
      modelSelect.appendChild(option);
      modelSelect.value = model;
    }
  } catch (e) {
    console.error('加载渠道配置失败', e);
    // 降级方案：使用日志中的模型
    const modelSelect = document.getElementById('testKeyModel');
    modelSelect.innerHTML = '';
    const option = document.createElement('option');
    option.value = model;
    option.textContent = model;
    modelSelect.appendChild(option);
    modelSelect.value = model;
    updateTestKeyIndexInfo(t('logs.testKeyChannelLoadFailed'));
  }
}

function closeTestKeyModal() {
  document.getElementById('testKeyModal').classList.remove('show');
  testingKeyData = null;
}

function resetTestKeyModal() {
  document.getElementById('testKeyProgress').classList.remove('show');
  document.getElementById('testKeyResult').classList.remove('show', 'success', 'error');
  document.getElementById('runKeyTestBtn').disabled = false;
  document.getElementById('testKeyContent').value = logsDefaultTestContent;
  document.getElementById('testKeyStream').checked = true;
  updateTestKeyIndexInfo('');
  // 重置模型选择框
  const modelSelect = document.getElementById('testKeyModel');
  modelSelect.innerHTML = `<option value="">${escapeHtml(t('common.loading'))}</option>`;
}

async function runKeyTest() {
  if (!testingKeyData) return;

  const modelSelect = document.getElementById('testKeyModel');
  const contentInput = document.getElementById('testKeyContent');
  const streamCheckbox = document.getElementById('testKeyStream');
  const selectedModel = modelSelect.value;
  const testContent = contentInput.value.trim() || logsDefaultTestContent;
  const streamEnabled = streamCheckbox.checked;

  if (!selectedModel) {
    if (window.showError) window.showError(t('logs.selectTestModel'));
    return;
  }

  // 显示进度
  document.getElementById('testKeyProgress').classList.add('show');
  document.getElementById('testKeyResult').classList.remove('show');
  document.getElementById('runKeyTestBtn').disabled = true;

  try {
    // 构建测试请求（使用用户选择的模型）
    // 决策渠道日志（system_one）测试不带 client_protocol，后端固定发原生 /v1/systemone
    const clientProtocol = testingKeyData.clientProtocol || 'anthropic';
    const testRequest = {
      model: selectedModel,
      stream: streamEnabled,
      content: testContent,
      client_protocol: clientProtocol === 'system_one' ? undefined : clientProtocol
    };
    if (testingKeyData && testingKeyData.keyIndex !== null && testingKeyData.keyIndex !== undefined) {
      testRequest.key_index = testingKeyData.keyIndex;
    }

    const testResult = await fetchDataWithAuth(`/admin/channels/${testingKeyData.channelId}/test`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(testRequest)
    });

    displayKeyTestResult(testResult || { success: false, error: t('error.emptyResponse') });
  } catch (e) {
    console.error('测试失败', e);
    displayKeyTestResult({
      success: false,
      error: t('channels.test.requestFailed') + e.message
    });
  } finally {
    document.getElementById('testKeyProgress').classList.remove('show');
    document.getElementById('runKeyTestBtn').disabled = false;
  }
}

function displayKeyTestResult(result) {
  const testResultDiv = document.getElementById('testKeyResult');
  const contentDiv = document.getElementById('testKeyResultContent');
  const detailsDiv = document.getElementById('testKeyResultDetails');

  testResultDiv.classList.remove('success', 'error');
  testResultDiv.classList.add('show');

  if (result.success) {
    testResultDiv.classList.add('success');
    contentDiv.innerHTML = `
          <div style="display: flex; align-items: center; gap: 8px;">
            <span style="font-size: 18px;">✅</span>
            <strong>${escapeHtml(result.message || t('channels.test.apiTestSuccess'))}</strong>
          </div>
        `;

    let details = `${escapeHtml(t('channels.test.responseTime'))}: ${result.duration_ms}ms`;
    if (result.status_code) {
      details += ` | ${escapeHtml(t('channels.test.statusCode'))}: ${result.status_code}`;
    }

    // 显示响应文本
    if (result.response_text) {
      details += `
            <div style="margin-top: 12px;">
              <h4 style="margin-bottom: 8px; color: var(--neutral-700);">${escapeHtml(t('channels.test.apiResponseContent'))}</h4>
              <div style="padding: 12px; background: var(--neutral-50); border-radius: 4px; border: 1px solid var(--neutral-200); color: var(--neutral-700); white-space: pre-wrap; font-family: monospace; font-size: 0.9em; max-height: 300px; overflow-y: auto;">${escapeHtml(result.response_text)}</div>
            </div>
          `;
    }

    // 显示完整API响应
    if (result.api_response) {
      const responseId = 'api-response-' + Date.now();
      details += `
            <div style="margin-top: 12px;">
              <h4 style="margin-bottom: 8px; color: var(--neutral-700);">${escapeHtml(t('channels.test.fullApiResponse'))}</h4>
              <button type="button" class="btn btn-secondary btn-sm" data-action="toggle-response" data-response-target="${responseId}" style="margin-bottom: 8px;">${escapeHtml(t('channels.test.toggleResponse'))}</button>
              <div id="${responseId}" style="display: none; padding: 12px; background: var(--neutral-50); border-radius: 4px; border: 1px solid var(--neutral-200); color: var(--neutral-700); white-space: pre-wrap; font-family: monospace; font-size: 0.85em; max-height: 400px; overflow-y: auto;">${escapeHtml(JSON.stringify(result.api_response, null, 2))}</div>
            </div>
          `;
    }

    detailsDiv.innerHTML = details;
  } else {
    testResultDiv.classList.add('error');
    contentDiv.innerHTML = `
          <div style="display: flex; align-items: center; gap: 8px;">
            <span style="font-size: 18px;">❌</span>
            <strong>${escapeHtml(t('channels.msg.testFailed'))}</strong>
          </div>
        `;

    let details = `<p style="color: var(--error-600); margin-top: 8px;">${escapeHtml(result.error || t('error.unknown'))}</p>`;

    if (result.status_code) {
      details += `<p style="margin-top: 8px;">${escapeHtml(t('channels.test.statusCode'))}: ${result.status_code}</p>`;
    }

    if (result.raw_response) {
      const rawId = 'raw-response-' + Date.now();
      details += `
            <div style="margin-top: 12px;">
              <h4 style="margin-bottom: 8px; color: var(--neutral-700);">${escapeHtml(t('channels.test.rawResponse'))}</h4>
              <button type="button" class="btn btn-secondary btn-sm" data-action="toggle-response" data-response-target="${rawId}" style="margin-bottom: 8px;">${escapeHtml(t('channels.test.toggleResponse'))}</button>
              <div id="${rawId}" style="display: none; padding: 12px; background: var(--neutral-50); border-radius: 4px; border: 1px solid var(--neutral-200); color: var(--error-700); white-space: pre-wrap; font-family: monospace; font-size: 0.85em; max-height: 400px; overflow-y: auto;">${escapeHtml(result.raw_response)}</div>
            </div>
          `;
    }

    detailsDiv.innerHTML = details;
  }
}

// ========== 删除 Key（从日志列表入口） ==========
async function deleteKeyFromLog(channelId, channelName, maskedApiKey, apiKeyHash = '') {
  if (!channelId || !maskedApiKey) return;

  const confirmDel = await window.showConfirm({
    title: t('logs.deleteKeyTitle'),
    message: t('logs.deleteKeyConfirm', { channel: channelName || ('#' + channelId), key: maskedApiKey }),
    confirmText: t('common.delete'),
    danger: true
  });
  if (!confirmDel) return;

  try {
    // 通过 logs 返回的哈希优先精确匹配 key_index；无哈希时回退掩码匹配
    const apiKeys = await fetchDataWithAuth(`/admin/channels/${channelId}/keys`);
    const { keyIndex, matchCount, method } = await resolveKeyIndexForLogEntry(apiKeys, maskedApiKey, apiKeyHash);
    if (keyIndex === null) {
      if (matchCount > 1) {
        window.showWarning(t(method === 'hash' ? 'logs.deleteKeyAmbiguousHash' : 'logs.deleteKeyAmbiguousMask'));
      } else {
        window.showError(t('logs.deleteKeyNotMatched'));
      }
      return;
    }

    // 删除Key
    const delResult = await fetchDataWithAuth(`/admin/channels/${channelId}/keys/${keyIndex}`, { method: 'DELETE' });

    window.showSuccess(t('logs.keyDeleted', { index: keyIndex + 1, key: maskedApiKey }));

    // 如果没有剩余Key，询问是否删除渠道
    if (delResult && delResult.remaining_keys === 0) {
      const delChannel = await window.showConfirm({
        title: t('logs.deleteChannelTitle'),
        message: t('logs.deleteChannelConfirm'),
        confirmText: t('common.delete'),
        danger: true
      });
      if (delChannel) {
        const chResp = await fetchAPIWithAuth(`/admin/channels/${channelId}`, { method: 'DELETE' });
        if (!chResp.success) throw new Error(chResp.error || t('logs.deleteChannelFailed'));
        window.showSuccess(t('logs.channelDeleted'));
      }
    }

    // 刷新日志列表
    load();
  } catch (e) {
    console.error('删除Key失败', e);
    window.showError(e.message || t('logs.deleteKeyFailed'));
  }
}

// ============================================================================
// Debug Log Modal
// ============================================================================

function formatJsonSafe(str) {
  if (!str) return '';
  try {
    return JSON.stringify(JSON.parse(str), null, 2);
  } catch {
    return str;
  }
}

function formatHeaderLines(headers) {
  if (!headers) return '';
  if (typeof headers === 'string') {
    try { headers = JSON.parse(headers); } catch { return headers; }
  }
  if (typeof headers !== 'object') return '';
  headers = window.maskSensitiveHeaders(headers);
  const lines = [];
  for (const [key, value] of Object.entries(headers)) {
    if (Array.isArray(value)) {
      value.forEach(v => lines.push(`${key}: ${v}`));
    } else {
      lines.push(`${key}: ${value}`);
    }
  }
  return lines.join('\n');
}

function composeDebugRequest(method, url, headerData, bodyData) {
  const parts = [];
  parts.push(`${method || 'POST'} ${url || ''}`);
  const headers = formatHeaderLines(headerData);
  if (headers) parts.push(headers);
  const body = formatJsonSafe(bodyData);
  if (body) {
    parts.push('');
    parts.push(body);
  }
  return parts.join('\n');
}

function composeDebugResponse(status, headerData, bodyData, upstreamError) {
  const parts = [];
  if (status) parts.push('HTTP ' + status);
  if (upstreamError) {
    if (!status) parts.push('UPSTREAM TRANSPORT ERROR (no HTTP response)');
    parts.push(String(upstreamError));
  }
  const headers = formatHeaderLines(headerData);
  if (headers) parts.push(headers);
  const body = formatJsonSafe(bodyData);
  if (body) {
    parts.push('');
    parts.push(body);
  }
  return parts.join('\n');
}

function composeDebugRawRequest(data) {
  if (data?.protocol_transformed) {
    return composeDebugRequest(data.req_method, data.original_req_url, data.original_req_headers, data.original_req_body);
  }
  return composeDebugRequest(data?.req_method, data?.req_url, data?.req_headers, data?.req_body);
}

function composeDebugRawResponse(data) {
  return composeDebugResponse(data?.resp_status, data?.resp_headers, data?.resp_body, data?.upstream_error);
}

function composeDebugTranslatedRequest(data) {
  return composeDebugRequest(data?.req_method, data?.req_url, data?.req_headers, data?.req_body);
}

function composeDebugTranslatedResponse(data) {
  return composeDebugResponse(data?.translated_resp_status, data?.translated_resp_headers, data?.translated_resp_body);
}

function setDebugTabLabel(buttonId, key, fallback) {
  const button = document.getElementById(buttonId);
  if (!button) return;
  button.dataset.i18n = key;
  button.textContent = (typeof t === 'function' ? t(key) : '') || fallback;
}

function activateDebugTab(target) {
  const modal = document.getElementById('debugLogModal');
  if (!modal) return;
  modal.querySelectorAll('.upstream-tab').forEach(tab => {
    tab.classList.toggle('active', tab.dataset.tab === target);
  });
  modal.querySelectorAll('.upstream-tab-panel').forEach(panel => {
    panel.classList.toggle('active', panel.dataset.tab === target);
  });
  updateDebugActionButtons();
}

function configureDebugProtocolTabs(data) {
  const transformed = !!data?.protocol_transformed;
  const translatedRequestTab = document.getElementById('debugTranslatedRequestTabBtn');
  const translatedResponseTab = document.getElementById('debugTranslatedResponseTabBtn');
  if (translatedRequestTab) translatedRequestTab.hidden = !transformed;
  if (translatedResponseTab) translatedResponseTab.hidden = !transformed;

  setDebugTabLabel('debugRequestTabBtn', transformed ? 'logs.debugOriginalRequest' : 'logs.debugRequest', transformed ? '原始请求' : '请求');
  setDebugTabLabel('debugTranslatedRequestTabBtn', 'logs.debugTranslatedRequest', '转换后请求');
  setDebugTabLabel('debugResponseTabBtn', transformed ? 'logs.debugOriginalResponse' : 'logs.debugResponse', transformed ? '原始响应' : '响应');
  setDebugTabLabel('debugTranslatedResponseTabBtn', 'logs.debugTranslatedResponse', '转换后响应');

  const activeTab = document.querySelector('#debugLogModal .upstream-tab.active');
  if (!activeTab || activeTab.hidden) activateDebugTab('request');
}

const ACTIVE_DEBUG_LOG_REFRESH_INTERVAL_MS = 1500;
let activeDebugLogRefreshTimer = null;
let activeDebugLogRefreshInFlight = false;
let debugLogWrapEnabled = true;
let currentDebugLogData = null;
let currentDebugLogUrl = '';
/**
 * 各 Debug 页签的原始/合并视图；请求在前端解析，响应交给后端按协议合并流式事件。
 * Codex 续接轮次的请求体只有增量 input，合并视图优先用服务端另存的完整会话请求体。
 */
const debugMergeViews = {
  request: {
    rawId: 'debugReqRaw',
    mergedId: 'debugReqMerged',
    isRequest: true,
    body: data => data.session_req_body || (data.protocol_transformed ? data.original_req_body : data.req_body)
  },
  'translated-request': {
    rawId: 'debugTranslatedReqRaw',
    mergedId: 'debugTranslatedReqMerged',
    isRequest: true,
    body: data => data.req_body
  },
  response: {
    rawId: 'debugRespRaw',
    mergedId: 'debugRespMerged',
    body: data => data.resp_body
  },
  'translated-response': {
    rawId: 'debugTranslatedRespRaw',
    mergedId: 'debugTranslatedRespMerged',
    body: data => data.translated_resp_body
  }
};
const debugMergedStates = Object.fromEntries(
  Object.keys(debugMergeViews).map(tab => [tab, { visible: false, sourceBody: null, loading: false }])
);

/**
 * @brief 打开历史日志详情，包括列表 API 返回的脱敏耗时。
 * @param logId 历史日志 ID。
 * @param privacyMaskNS 当前日志的扫描纳秒数，缺省为 NaN。
 * @return 详情完成加载的 Promise。
 */
async function showDebugLogModal(logId, privacyMaskNS) {
  const entry = displayedLogs.find(item => item.id === logId);
  // 令牌用户与无渠道日志没有可查看的 Debug 正文，详情只含流量
  const url = canInspectDebugLog(entry) ? `/admin/debug-logs/${logId}` : '';
  return showDebugLogModalFromUrl(url, { privacyMaskNS, entry });
}

async function showActiveDebugLogModal(activeRequestId) {
  return showDebugLogModalFromUrl(
    `/admin/active-requests/${activeRequestId}/debug-log`,
    { activeRequestId }
  );
}

async function showDebugLogModalFromUrl(url, opts = {}) {
  const modal = document.getElementById('debugLogModal');
  const loading = document.getElementById('debugLogLoading');
  const error = document.getElementById('debugLogError');
  const content = document.getElementById('debugLogContent');

  // 若上一次模态框未清理，先停掉旧的轮询
  stopActiveDebugLogPolling();

  const traffic = document.getElementById('debugLogTraffic');
  traffic.innerHTML = opts.entry ? buildLogTrafficHtml(opts.entry) : '';
  traffic.hidden = !opts.entry;
  modal.querySelector('.modal-content').classList.toggle('upstream-detail-modal-content--compact', !url);
  const title = document.getElementById('debugLogTitleText');
  title.dataset.i18n = url ? 'logs.debugLogTitle' : 'logs.detailTitle';
  title.textContent = t(title.dataset.i18n);

  loading.style.display = url ? '' : 'none';
  error.style.display = 'none';
  error.innerHTML = '';
  error.textContent = '';
  content.style.display = 'none';
  setDebugLogStatus(null);
  renderDebugPrivacySummary(null);
  currentDebugLogData = null;
  currentDebugLogUrl = url;
  modal.classList.add('show');

  // Reset tabs
  configureDebugProtocolTabs(null);
  activateDebugTab('request');
  resetDebugMergedViews();
  applyDebugLogWrapMode();
  updateDebugActionButtons();
  if (!url) return;

  try {
    const { res, payload } = await fetchAPIWithAuthRaw(url);
    if (!payload.success) {
      if (res.status === 404) {
        loading.style.display = 'none';
        error.innerHTML = buildDebugLogUnavailableHtml(payload.data || null, opts.privacyMaskNS);
        error.style.display = '';
        return;
      }
      throw new Error(payload.error || t('logs.loadFailed'));
    }

    const data = payload.data || {};
    currentDebugLogData = data;
    loading.style.display = 'none';
    content.style.display = 'flex';

    configureDebugProtocolTabs(data);
    renderDebugPrivacySummary(data, opts.privacyMaskNS);
    window.setHighlightedCodeContent('debugReqRaw', composeDebugRawRequest(data), 'request');
    window.setHighlightedCodeContent('debugTranslatedReqRaw', composeDebugTranslatedRequest(data), 'request');
    window.setHighlightedCodeContent('debugRespRaw', composeDebugRawResponse(data), 'response');
    window.setHighlightedCodeContent('debugTranslatedRespRaw', composeDebugTranslatedResponse(data), 'response');
    resetDebugMergedViews();

    // 如果是实时活跃请求，启动轮询
    const activeRequestId = Number(opts.activeRequestId);
    if (Number.isFinite(activeRequestId) && activeRequestId > 0) {
      startActiveDebugLogPolling(activeRequestId);
    }
  } catch (e) {
    loading.style.display = 'none';
    error.textContent = e.message || t('logs.loadFailed');
    error.style.display = '';
  }
}

function setDebugLogStatus(kind) {
  const el = document.getElementById('debugLogStatus');
  if (!el) return;
  el.classList.remove('debug-log-status--refreshing', 'debug-log-status--finished');
  if (!kind) {
    el.hidden = true;
    el.textContent = '';
    return;
  }
  if (kind === 'refreshing') {
    el.classList.add('debug-log-status--refreshing');
    el.textContent = (typeof t === 'function' ? t('logs.debugRefreshing') : '正在更新…') || '正在更新…';
  } else if (kind === 'finished') {
    el.classList.add('debug-log-status--finished');
    el.textContent = (typeof t === 'function' ? t('logs.debugRequestFinished') : '请求已结束') || '请求已结束';
  }
  el.hidden = false;
}

/**
 * @brief 展示日志脱敏扫描耗时、外发占位符统计与按类别定位按钮。
 * @param data 可选的 Debug 日志正文和请求信息。
 * @param privacyMaskNS 可选的扫描纳秒数；与正文均未提供时清空面板。
 */
function renderDebugPrivacySummary(data, privacyMaskNS) {
  const el = document.getElementById('debugPrivacySummary');
  if (!el) return;
  const stats = data ? window.privacyPlaceholderStats(data.req_body) : null;
  const duration = formatLogPrivacyDuration(privacyMaskNS);
  el.replaceChildren();
  if (duration) {
    const timing = document.createElement('span');
    timing.textContent = t('logs.privacyMaskDuration', {duration});
    el.append(timing);
  }
  if (stats?.values > 0) {
    const text = document.createElement('span');
    text.textContent = t('logs.debugPrivacySummary', { count: stats.occurrences });
    const kinds = document.createElement('span');
    kinds.className = 'debug-privacy-summary__kinds';
    for (const [kind, count] of stats.kinds) {
      const chip = document.createElement('button');
      chip.type = 'button';
      chip.className = 'debug-privacy-summary__kind';
      chip.dataset.privacyKind = kind;
      chip.textContent = `${kind} ×${count}`;
      chip.title = t('logs.debugPrivacyJump', { kind });
      kinds.append(chip);
    }
    el.append(text, kinds);
  }
  el.hidden = !el.hasChildNodes();
}

/**
 * @brief 切到实际外发请求，循环定位同类脱敏占位符并展开其折叠祖先。
 * @param kind 脱敏统计按钮对应的占位符类别。
 */
function jumpToDebugPrivacyPlaceholder(kind) {
  const transformed = currentDebugLogData.protocol_transformed;
  activateDebugTab(transformed ? 'translated-request' : 'request');
  const pre = document.getElementById(transformed ? 'debugTranslatedReqRaw' : 'debugReqRaw');
  const matches = Array.from(pre.querySelectorAll('mark.privacy-placeholder'))
    .filter(mark => mark.dataset.privacyKind === kind);
  if (matches.length === 0) return;
  const current = pre.querySelector('.privacy-placeholder--active');
  const next = matches[(matches.indexOf(current) + 1) % matches.length];
  current?.classList.remove('privacy-placeholder--active');
  next.classList.add('privacy-placeholder--active');
  const regions = next.closest('.code-line').dataset.foldRegion;
  for (const id of regions ? regions.split(' ') : []) {
    const toggle = pre.querySelector(`[data-fold-toggle="${id}"]`);
    if (toggle.getAttribute('aria-expanded') === 'false') toggle.click();
  }
  next.scrollIntoView({ block: 'center', inline: 'center' });
}

function startActiveDebugLogPolling(activeRequestId) {
  stopActiveDebugLogPolling();
  setDebugLogStatus('refreshing');
  activeDebugLogRefreshTimer = setInterval(() => {
    refreshActiveDebugLogOnce(activeRequestId);
  }, ACTIVE_DEBUG_LOG_REFRESH_INTERVAL_MS);
}

function stopActiveDebugLogPolling() {
  if (activeDebugLogRefreshTimer) {
    clearInterval(activeDebugLogRefreshTimer);
    activeDebugLogRefreshTimer = null;
  }
  activeDebugLogRefreshInFlight = false;
}

async function refreshActiveDebugLogOnce(activeRequestId) {
  if (activeDebugLogRefreshInFlight) return;
  // 模态框已关闭则停止
  const modal = document.getElementById('debugLogModal');
  if (!modal || !modal.classList.contains('show')) {
    stopActiveDebugLogPolling();
    return;
  }
  activeDebugLogRefreshInFlight = true;
  try {
    const url = `/admin/active-requests/${activeRequestId}/debug-log`;
    const { res, payload } = await fetchAPIWithAuthRaw(url);
    if (!payload.success) {
      if (res.status === 404) {
        // 请求已结束，停止轮询并提示，保留最后一次成功拉到的快照
        stopActiveDebugLogPolling();
        setDebugLogStatus('finished');
        return;
      }
      // 其他错误：保持现状，下个 tick 再试
      return;
    }
    const data = payload.data || {};
    currentDebugLogData = data;
    updateDebugLogContentPreserveScroll(data);
  } catch (_) {
    // 网络抖动：忽略，下个 tick 继续
  } finally {
    activeDebugLogRefreshInFlight = false;
  }
}

function updateDebugLogContentPreserveScroll(data) {
  configureDebugProtocolTabs(data);
  renderDebugPrivacySummary(data);
  updateDebugPanePreserveScroll('debugReqRaw', composeDebugRawRequest(data), 'request');
  updateDebugPanePreserveScroll('debugTranslatedReqRaw', composeDebugTranslatedRequest(data), 'request');
  updateDebugPanePreserveScroll('debugRespRaw', composeDebugRawResponse(data), 'response');
  updateDebugPanePreserveScroll('debugTranslatedRespRaw', composeDebugTranslatedResponse(data), 'response');
  for (const tab of Object.keys(debugMergeViews)) {
    if (debugMergedStates[tab].visible) {
      void refreshDebugMergedView(data, tab);
    }
  }
}

function updateDebugPanePreserveScroll(targetId, text, mode) {
  const pre = document.getElementById(targetId);
  if (!pre) return;
  // 内容未变化则跳过，避免破坏选区与滚动
  const prevText = pre._rawText || '';
  const nextText = mode === 'markdown' ? mergedResponseRawText(text) : (text || '');
  if (prevText === nextText) return;

  const stickToBottom = isScrolledToBottom(pre);
  const prevScrollTop = pre.scrollTop;

  if (mode === 'markdown') {
    window.MergedRequestView.renderResponse(pre, text);
  } else {
    window.setHighlightedCodeContent(targetId, text || '', mode);
  }

  if (stickToBottom) {
    pre.scrollTop = pre.scrollHeight;
  } else {
    pre.scrollTop = prevScrollTop;
  }
}

function mergedResponseRawText(response) {
  if (response && typeof response === 'object' && !Array.isArray(response)) {
    return [
      response.reasoning || response.thinking || '',
      response.content ?? response.text ?? '',
      response.tools ?? response.toolCalls ?? response.functionCalls ?? ''
    ]
      .map(value => String(value || '').trim())
      .filter(Boolean)
      .join('\n\n');
  }
  return String(response || '');
}

function isScrolledToBottom(el) {
  if (!el) return false;
  const threshold = 8; // 像素容差
  return el.scrollHeight - el.scrollTop - el.clientHeight <= threshold;
}

function closeDebugLogModal() {
  stopActiveDebugLogPolling();
  setDebugLogStatus(null);
  currentDebugLogData = null;
  resetDebugMergedViews();
  document.getElementById('debugLogModal').classList.remove('show');
}

function updateDebugWrapButton() {
  const wrapBtn = document.getElementById('debugWrapBtn');
  if (!wrapBtn) return;
  wrapBtn.classList.toggle('active', debugLogWrapEnabled);
  wrapBtn.setAttribute('aria-pressed', debugLogWrapEnabled ? 'true' : 'false');
  wrapBtn.dataset.i18n = debugLogWrapEnabled ? 'logs.debugWrap' : 'logs.debugNoWrap';
  wrapBtn.textContent = (typeof t === 'function' ? t(wrapBtn.dataset.i18n) : '') ||
    (debugLogWrapEnabled ? '换行' : '不换行');
}

function applyDebugLogWrapMode() {
  document.querySelectorAll('#debugLogModal .upstream-pre').forEach(pre => {
    pre.classList.toggle('upstream-pre--nowrap', !debugLogWrapEnabled);
  });
  document.querySelectorAll('#debugLogModal .upstream-merged-markdown').forEach(merged => {
    merged.classList.toggle('upstream-merged-markdown--nowrap', !debugLogWrapEnabled);
  });
  updateDebugWrapButton();
}

function setDebugLogWrapEnabled(enabled) {
  debugLogWrapEnabled = !!enabled;
  applyDebugLogWrapMode();
}

/**
 * @brief 按当前页签同步复制目标与合并按钮状态
 */
function updateDebugActionButtons() {
  const activeTab = activeDebugMergeTab();
  const view = debugMergeViews[activeTab];
  const mergedVisible = view ? debugMergedStates[activeTab].visible : false;
  const copyBtn = document.querySelector('#debugLogModal .upstream-copy-btn--tabs');
  if (copyBtn && view) {
    copyBtn.dataset.copyTarget = mergedVisible ? view.mergedId : view.rawId;
  }

  const mergeBtn = document.getElementById('debugMergeBtn');
  if (mergeBtn) {
    mergeBtn.hidden = !view;
    const key = mergedVisible ? 'logs.debugRaw' : 'logs.debugMerge';
    mergeBtn.classList.toggle('active', mergedVisible);
    mergeBtn.setAttribute('aria-pressed', mergedVisible ? 'true' : 'false');
    mergeBtn.dataset.i18n = key;
    mergeBtn.textContent = (typeof t === 'function' ? t(key) : '') || (mergedVisible ? '原始' : '合并');
  }
}

/**
 * @brief 读取当前激活且支持合并的 Debug 页签
 * @return 页签名；未知页签返回空串
 */
function activeDebugMergeTab() {
  const tab = document.querySelector('#debugLogModal .upstream-tab.active')?.dataset.tab;
  return debugMergeViews[tab] ? tab : '';
}

/**
 * @brief 切换指定页签的原始/合并视图，显示合并视图时按需渲染
 * @param visible 是否显示合并视图
 * @param tab debugMergeViews 中的页签名
 */
function setDebugMergedVisible(visible, tab) {
  const view = debugMergeViews[tab];
  const state = debugMergedStates[tab];
  state.visible = !!visible;
  document.getElementById(view.rawId).hidden = state.visible;
  document.getElementById(view.mergedId).hidden = !state.visible;
  updateDebugActionButtons();

  if (state.visible) {
    void refreshDebugMergedView(currentDebugLogData, tab);
  }
}

/**
 * @brief 清空全部合并视图并恢复原始视图，用于打开或关闭弹窗
 */
function resetDebugMergedViews() {
  for (const [tab, view] of Object.entries(debugMergeViews)) {
    const state = debugMergedStates[tab];
    state.visible = false;
    state.sourceBody = null;
    state.loading = false;
    const raw = document.getElementById(view.rawId);
    const merged = document.getElementById(view.mergedId);
    if (raw) raw.hidden = false;
    if (!merged) continue;
    merged.hidden = true;
    merged.replaceChildren();
    merged._rawText = '';
  }
  updateDebugActionButtons();
}

/**
 * @brief 按当前日志数据刷新指定页签的合并视图，正文未变化时跳过
 * @param data 当前 Debug 日志数据；为空时不渲染
 * @param tab debugMergeViews 中的页签名
 * @return 渲染完成的 Promise；响应合并失败时在视图内显示错误
 * @note 请求视图同步渲染并保留滚动位置；响应视图由后端按日志地址读取正文合并，同一时刻只发一个请求
 */
async function refreshDebugMergedView(data, tab) {
  const view = debugMergeViews[tab];
  const state = debugMergedStates[tab];
  if (!data || state.loading) return;
  const sourceBody = String(view.body(data) || '');
  if (state.sourceBody === sourceBody) return;
  if (view.isRequest) {
    state.sourceBody = sourceBody;
    const merged = document.getElementById(view.mergedId);
    const scrollTop = merged.scrollTop;
    window.MergedRequestView.render(merged, sourceBody);
    merged.scrollTop = scrollTop;
    return;
  }
  state.loading = true;
  const mergedEl = document.getElementById(view.mergedId);
  // 只在首次加载时占位；运行中请求的后续刷新直接替换内容，避免闪烁和丢失滚动位置
  const firstLoad = state.sourceBody === null;
  if (firstLoad) window.MergedRequestView.renderResponse(mergedEl, { content: t('common.loading') });
  try {
    const merged = await window.MergedResponseClient.mergeDebugLogResponse(
      currentDebugLogUrl, tab === 'translated-response', sourceBody
    );
    state.sourceBody = sourceBody;
    updateDebugPanePreserveScroll(view.mergedId, merged, 'markdown');
    if (firstLoad) mergedEl.scrollTop = 0;
  } catch (e) {
    window.MergedRequestView.renderResponse(mergedEl, { content: e?.message || t('logs.debugMergeFailed') });
  } finally {
    state.loading = false;
  }
}

// Tab switch + copy button delegation for debug log modal.
// 部分测试桩只提供最小 document API，这里避免在脚本加载阶段就假定完整 DOM 存在。
if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
  document.addEventListener('click', (e) => {
    const privacyKind = e.target.closest('#debugPrivacySummary button[data-privacy-kind]');
    if (privacyKind) {
      jumpToDebugPrivacyPlaceholder(privacyKind.dataset.privacyKind);
      return;
    }

    const tab = e.target.closest('#debugLogModal .upstream-tab');
    if (tab) {
      activateDebugTab(tab.dataset.tab);
      return;
    }

    const mergeBtn = e.target.closest('#debugLogModal [data-action="merge-debug-view"]');
    if (mergeBtn) {
      const tab = activeDebugMergeTab();
      if (tab) setDebugMergedVisible(!debugMergedStates[tab].visible, tab);
      return;
    }

    const wrapBtn = e.target.closest('#debugLogModal [data-action="toggle-debug-wrap"]');
    if (wrapBtn) {
      setDebugLogWrapEnabled(!debugLogWrapEnabled);
      return;
    }

    const copyBtn = e.target.closest('#debugLogModal .upstream-copy-btn');
    if (copyBtn) {
      const targetId = copyBtn.dataset.copyTarget;
      const pre = document.getElementById(targetId);
      if (!pre) return;
      const text = pre._rawText || pre.textContent || '';
      window.copyToClipboard(text).then(() => {
        const orig = copyBtn.textContent;
        copyBtn.textContent = '\u2713';
        copyBtn.classList.add('copied');
        setTimeout(() => { copyBtn.textContent = orig; copyBtn.classList.remove('copied'); }, 1500);
      }).catch(() => {});
    }
  });
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = { isPrefixOrSuffixVariant, buildLogModelDisplay, buildCacheCreationDisplay, describeLogTraffic, applyColVisibility, renderColToggleMenu, showDebugLogModal };
}

if (typeof window !== 'undefined') {
  window.i18n?.onLocaleChange?.(() => {
    if (displayedLogs !== null) {
      renderLogs(displayedLogs);
      window.i18n.translatePage();
    }
  });
}
