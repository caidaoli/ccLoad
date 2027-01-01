/**
 * 生成有效优先级显示HTML
 * @param {Object} channel - 渠道数据
 * @returns {string} HTML字符串
 */
function formatHealthScoreDisplay(value) {
  const num = Number(value);
  if (!Number.isFinite(num)) return '';
  const formatted = num.toFixed(1);
  return formatted.endsWith('.0') ? formatted.slice(0, -2) : formatted;
}

function buildPriorityRow(rowClass, valueClass, value) {
  return `<div class="ch-priority-row ${rowClass}"><span class="${valueClass}">${value}</span></div>`;
}

const CHANNEL_PRIORITY_MIN = -99999;
const CHANNEL_PRIORITY_MAX = 9999999;
const CHANNEL_WEIGHT_MAX = 10000;

// 列表只展示客户端请求用的模型名（去重），重定向目标在编辑页查看。
function channelModelNames(models) {
  const names = (Array.isArray(models) ? models : [])
    .map(entry => String(entry?.model || entry || '').trim())
    .filter(Boolean);
  return [...new Set(names)];
}

// 行内最多预渲染的模型标签数：再宽的列也放不下更多，避免模型很多的渠道每行常驻大量 DOM。
const CHANNEL_INLINE_MODEL_LIMIT = 12;

function buildChannelModelChipHtml(model) {
  const name = escapeChannelRefreshText(model);
  return `<button type="button" class="ch-model-chip" data-model="${name}" title="${name}">${name}</button>`;
}

/**
 * @brief 仅预渲染行内标签，按完整总数计算宽度适配后的 +N。
 * @param channelID 渠道 ID。
 * @param models 请求名预览或完整模型配置。
 * @param modelCount 摘要对应的去重总数，完整配置时省略。
 * @return 标签与展开按钮 HTML，无模型时为空串。
 */
function buildChannelModelListHtml(channelID, models, modelCount) {
  const names = channelModelNames(models);
  if (names.length === 0) return '';
  const total = modelCount ?? names.length;
  const chips = names.slice(0, CHANNEL_INLINE_MODEL_LIMIT).map(buildChannelModelChipHtml).join('');
  return `<div class="ch-model-picker" data-model-count="${total}"><span class="ch-model-list">${chips}</span><button type="button" class="ch-model-toggle" data-channel-id="${channelID}" aria-expanded="false" hidden>+${total}</button></div>`;
}

/**
 * @brief 复用行内的转义和复制行为，生成当前可见的模型标签。
 * @param names 当前窗口内的请求名。
 * @return 标签 HTML。
 */
function buildChannelModelPopoverHtml(names) {
  return names.map(buildChannelModelChipHtml).join('');
}

/**
 * @brief 按弹层实际右边缘左移，兼容窄屏下改由名称单元格定位的布局。
 * @param popover 已挂载并填充候选的模型弹层。
 */
function positionChannelModelPopover(popover) {
  popover.style.left = '';
  const right = popover.getBoundingClientRect().right;
  popover.style.left = `${Math.min(0, window.innerWidth - 24 - right)}px`;
}

/**
 * @brief 只展示行内放不下的模型；短列表直接折行，长列表按实际行高滚动渲染。
 * @param popover 已挂载的渠道模型弹层。
 * @param names 当前渠道的全部去重请求名。
 * @param shown 行内可见的请求名集合。
 */
function mountChannelModelPopover(popover, names, shown) {
  const hidden = names.filter(name => !shown.has(name));
  const windowSize = 40;
  if (hidden.length <= windowSize) {
    popover.innerHTML = buildChannelModelPopoverHtml(hidden);
    positionChannelModelPopover(popover);
    return;
  }

  const rowHeight = 32;
  popover.innerHTML = '<div class="ch-model-window"></div>';
  const list = popover.firstElementChild;
  list.style.setProperty('--model-row-height', `${rowHeight}px`);
  let start = -1;

  /**
   * @brief 以十行为步长更新窗口，上下留白保持滚动条对应完整列表。
   */
  function renderWindow() {
    const atEnd = start >= 0 && popover.scrollTop + popover.clientHeight >= popover.scrollHeight - 1;
    const { first, inset } = start < 0 ? { first: 0, inset: 0 } :
      window.virtualRowAnchor(list.children, start, popover.scrollTop, rowHeight);
    const next = Math.max(0, Math.min(hidden.length - windowSize, Math.floor(first / 10) * 10 - 10));
    if (next === start) return;
    start = next;
    const end = start + windowSize;
    list.style.paddingTop = `${start * rowHeight}px`;
    list.style.paddingBottom = `${(hidden.length - end) * rowHeight}px`;
    list.innerHTML = buildChannelModelPopoverHtml(hidden.slice(start, end));
    positionChannelModelPopover(popover);
    popover.scrollTop = atEnd ? popover.scrollHeight : list.children[Math.min(first, hidden.length - 1) - start].offsetTop + inset;
  }

  popover.addEventListener('scroll', renderWindow);
  renderWindow();
}

// 先放出全部标签并按最宽的「+N」预留位置，再按顺序挑放得下的标签：放不下的跳过，后面更短的继续补位；
// 整批先写后读再写，只触发一次布局。
function fitChannelModelLists(pickers) {
  const states = pickers.map(picker => {
    const list = picker.querySelector('.ch-model-list');
    const toggle = picker.querySelector('.ch-model-toggle');
    const chips = [...list.children];
    const total = Number(picker.dataset.modelCount) || chips.length;
    chips.forEach(chip => { chip.hidden = false; });
    toggle.hidden = false;
    toggle.textContent = `+${total}`;
    return { list, toggle, chips, total };
  });
  states.forEach(state => {
    const room = state.list.getBoundingClientRect().width + 0.5;
    const gap = parseFloat(getComputedStyle(state.list).columnGap) || 0;
    let used = -gap;
    state.shown = state.chips.map(chip => {
      const next = used + gap + chip.getBoundingClientRect().width;
      if (next > room) return false;
      used = next;
      return true;
    });
  });
  states.forEach(({ toggle, chips, total, shown }) => {
    chips.forEach((chip, index) => { chip.hidden = !shown[index]; });
    const visible = shown.filter(Boolean).length;
    toggle.hidden = visible >= total;
    toggle.textContent = `+${total - visible}`;
  });
}

let channelModelListObserver = null;

// 只在 URL 行宽度变化时重排：表格固定布局下宽度由列宽决定，不受标签增减影响，不会循环触发。
function observeChannelModelLists(root) {
  channelModelListObserver?.disconnect();
  if (typeof ResizeObserver !== 'function') return;
  const widths = new WeakMap();
  channelModelListObserver = new ResizeObserver(entries => {
    const pickers = [];
    entries.forEach(entry => {
      const width = entry.contentRect.width;
      if (widths.get(entry.target) === width) return;
      widths.set(entry.target, width);
      pickers.push(entry.target.querySelector('.ch-model-picker'));
    });
    if (pickers.length === 0) return;
    closeChannelModelPopovers();
    fitChannelModelLists(pickers);
  });
  root.querySelectorAll('.ch-model-picker').forEach(picker => {
    channelModelListObserver.observe(picker.closest('.ch-url-line'));
  });
}

/**
 * @brief 点击模型标签时复制原始请求名并提示结果。
 * @param model 未经 HTML 转义的完整模型名。
 * @return 复制并反馈结果的 Promise；空名时不操作。
 */
function copyChannelModelName(model) {
  if (!model) return Promise.resolve();
  return window.copyToClipboard(model).then(() => {
    if (window.showSuccess) window.showSuccess(window.t('channels.modelCopied', { model }));
  }).catch(() => {
    if (window.showError) window.showError(window.t('channels.keyCopyFailed'));
  });
}

function closeChannelModelPopovers() {
  document.querySelectorAll('.ch-model-toggle[aria-expanded="true"]').forEach((btn) => {
    btn.setAttribute('aria-expanded', 'false');
    btn.parentElement.querySelector('.ch-model-popover')?.remove();
  });
}

/**
 * @brief 展开时才获取摘要以外的请求名；已关闭或换页的弹层不接收迟到的响应。
 * @param btn 当前行的 +N 按钮。
 * @return 弹层加载结束的 Promise；失败时关闭弹层并提示。
 */
async function toggleChannelModelPopover(btn) {
  const wasOpen = btn.getAttribute('aria-expanded') === 'true';
  closeChannelModelPopovers();
  if (wasOpen) return;
  const channelID = Number(btn.dataset.channelId);
  const channel = channels.find(item => item.id === channelID);
  if (!channel) return;
  const popover = document.createElement('div');
  popover.className = 'ch-model-popover';
  btn.after(popover);
  btn.setAttribute('aria-expanded', 'true');
  let names = channel.model_preview ?? channelModelNames(channel.models);
  if (channel.model_count > names.length) {
    popover.textContent = window.t('common.loading');
    try {
      names = await loadChannelModelNames(channel);
      if (!popover.isConnected) return;
    } catch {
      if (!popover.isConnected) return;
      closeChannelModelPopovers();
      window.showError(window.t('channels.loadChannelsFailed'));
      return;
    }
  }
  const shown = new Set([...btn.parentElement.querySelectorAll('.ch-model-list > .ch-model-chip:not([hidden])')].map(chip => chip.dataset.model));
  mountChannelModelPopover(popover, names, shown);
}

function escapeChannelRefreshText(value) {
  if (value === null || value === undefined) return '';
  return String(value).replace(/[&<>"']/g, c => ({
    '&': '&amp;',
    '<': '&lt;',
    '>': '&gt;',
    '"': '&quot;',
    "'": '&#39;'
  }[c]));
}

/**
 * @brief 按公共能力集合判断是否为私有凭证渠道。
 * @param authType 渠道认证类型。
 * @return 属于私有凭证渠道返回 true，否则返回 false。
 */
function isCredentialChannelAuthType(authType) {
  return CREDENTIAL_CHANNEL_AUTH_TYPES.includes(authType);
}

/**
 * @brief 统一声明使用私有凭证编辑流程的认证类型。
 * @details 包含 Vertex 等没有额度查询接口的凭证渠道，不能直接代替额度能力集合。
 */
const CREDENTIAL_CHANNEL_AUTH_TYPES = [
  'loomy_session',
  'codex_oauth',
  'antigravity_oauth',
  'xai_oauth',
  'anthropic_oauth',
  'zai_oauth',
  'cursor_oauth',
  'codebuddy_oauth',
  'vertex_oauth',
  'qoder_oauth',
  'accio_oauth'
];

/**
 * @brief 从凭证类型中筛选支持额度查询的认证类型。
 * @details 排除没有额度接口的 Vertex，避免界面出现无法执行的刷新操作。
 */
const OAUTH_USAGE_AUTH_TYPES = CREDENTIAL_CHANNEL_AUTH_TYPES.filter(authType => authType !== 'vertex_oauth');

// Mirrors the backend check on the saved URL. URL() is unsuitable: it drops
// :443, resolves dot segments and hides empty userinfo before we can see them.
function isOpenCodeEndpoint(raw, prefix) {
  const text = String(raw || '').trim().replace(/#$/, '').trim();
  const match = /^https:\/\/([^/?#]*)([^?#]*)$/i.exec(text);
  if (!match || match[1].toLowerCase().replace(/:$/, '') !== 'opencode.ai') return false;
  let segments;
  try {
    segments = match[2].split('/').map(segment => decodeURIComponent(segment));
  } catch (_) {
    return false;
  }
  if (segments.some(segment => segment === '.' || segment === '..')) return false;
  const path = segments.join('/');
  return path === prefix || path.startsWith(`${prefix}/`);
}

function isOpenCodeGoEndpoint(raw) {
  return isOpenCodeEndpoint(raw, '/zen/go');
}

function isOpenCodeChannel(channel) {
  if (String(channel?.auth_type || 'api_key').trim().toLowerCase() !== 'api_key') return false;
  const entries = Array.isArray(channel?.urls) ? channel.urls : [];
  return entries.some(entry => {
    const raw = typeof entry === 'string' ? entry : entry?.url;
    return isOpenCodeEndpoint(raw, '/zen');
  });
}

// 头像按提供商取标志：OpenCode 由官方 URL 识别，认证类型仍是 api_key
function channelAvatarType(channel) {
  return isOpenCodeChannel(channel) ? 'opencode' : (channel?.auth_type || 'api_key');
}

function isOpenCodeGoChannel(channel) {
  const entries = Array.isArray(channel?.urls) ? channel.urls : [];
  return entries.some(entry => isOpenCodeGoEndpoint(typeof entry === 'string' ? entry : entry?.url));
}

function channelShowsOAuthUsage(channel) {
  return OAUTH_USAGE_AUTH_TYPES.includes(channel?.auth_type) || isOpenCodeGoChannel(channel);
}

function normalizeBatchRefreshChannelID(channelID) {
  if (typeof normalizeSelectedChannelID === 'function') {
    return normalizeSelectedChannelID(channelID);
  }
  const numericID = Number(channelID);
  if (!Number.isFinite(numericID) || numericID <= 0) return '';
  return String(Math.trunc(numericID));
}

function getBatchRefreshResult(channelID) {
  if (typeof batchRefreshResultsByChannelId === 'undefined' || !batchRefreshResultsByChannelId) return null;
  const key = normalizeBatchRefreshChannelID(channelID);
  if (!key) return null;
  return batchRefreshResultsByChannelId.get(key) || null;
}

function buildBatchRefreshResultSummary(result) {
  const fetched = Number.isFinite(Number(result.fetched)) ? Number(result.fetched) : 0;
  const added = Number.isFinite(Number(result.added)) ? Number(result.added) : 0;
  const removed = Number.isFinite(Number(result.removed)) ? Number(result.removed) : 0;
  const total = Number.isFinite(Number(result.total)) ? Number(result.total) : 0;

  switch (result.status) {
    case 'processing':
      return window.t('channels.batchRefreshRowProcessing');
    case 'updated':
      if (result.mode === 'replace') {
        return window.t('channels.batchRefreshRowUpdatedReplace', { fetched, removed, total });
      }
      return window.t('channels.batchRefreshRowUpdatedMerge', { fetched, added, total });
    case 'unchanged':
      return window.t('channels.batchRefreshRowUnchanged', { fetched, total });
    case 'failed':
      return window.t('channels.batchRefreshRowFailed', { error: result.summary || window.t('common.failed') });
    default:
      return '';
  }
}

function buildBatchRefreshStatusHtml(result) {
  if (!result || !result.status) return '';

  const status = result.status;
  const statusLabel = window.t(`channels.batchRefreshStatus.${status}`);
  const summary = buildBatchRefreshResultSummary(result);
  const escapedSummary = escapeChannelRefreshText(summary);
  const escapedTitle = escapeChannelRefreshText(result.detail || summary);
  const channelID = escapeChannelRefreshText(result.channelID || '');

  const statusHtml = `<span class="channel-refresh-result__status">${escapeChannelRefreshText(statusLabel)}</span>`;
  const summaryHtml = `<span class="channel-refresh-result__summary" title="${escapedTitle}">${escapedSummary}</span>`;

  if (status !== 'failed') {
    return `<div class="channel-refresh-result channel-refresh-result--${status}">${statusHtml}${summaryHtml}</div>`;
  }

  const detail = escapeChannelRefreshText(result.detail || result.summary || window.t('common.failed'));
  return `<div class="channel-refresh-result channel-refresh-result--failed">
    <div class="channel-refresh-result__line">
      ${statusHtml}${summaryHtml}
      <details class="channel-refresh-result__detail">
        <summary>${escapeChannelRefreshText(window.t('channels.batchRefreshDetail'))}</summary>
        <pre>${detail}</pre>
      </details>
      <button type="button" class="channel-refresh-result-action" data-action="clear-batch-refresh-result" data-channel-id="${channelID}">${escapeChannelRefreshText(window.t('channels.batchRefreshClear'))}</button>
    </div>
  </div>`;
}

function applyBatchRefreshResultClass(row, result) {
  if (!row) return;
  row.classList.remove(
    'channel-row-refresh-processing',
    'channel-row-refresh-updated',
    'channel-row-refresh-unchanged',
    'channel-row-refresh-failed'
  );
  if (result && result.status) {
    row.classList.add(`channel-row-refresh-${result.status}`);
  }
}

function renderChannelBatchRefreshResult(channelID) {
  const key = normalizeBatchRefreshChannelID(channelID);
  if (!key) return;
  const row = document.getElementById(`channel-${key}`);
  if (!row) return;
  const result = getBatchRefreshResult(key);
  applyBatchRefreshResultClass(row, result);
  const slot = row.querySelector('.ch-refresh-result-slot');
  if (slot) {
    slot.innerHTML = buildBatchRefreshStatusHtml(result);
  }
}

function setBatchRefreshResult(channelID, result) {
  if (typeof batchRefreshResultsByChannelId === 'undefined' || !batchRefreshResultsByChannelId) return;
  const key = normalizeBatchRefreshChannelID(channelID);
  if (!key) return;
  const nextResult = Object.assign({}, result, {
    channelID: key,
    stamp: Date.now()
  });
  batchRefreshResultsByChannelId.set(key, nextResult);
  renderChannelBatchRefreshResult(key);
}

function clearBatchRefreshResult(channelID) {
  if (typeof batchRefreshResultsByChannelId === 'undefined' || !batchRefreshResultsByChannelId) return;
  const key = normalizeBatchRefreshChannelID(channelID);
  if (!key) return;
  batchRefreshResultsByChannelId.delete(key);
  renderChannelBatchRefreshResult(key);
}

function clearAllBatchRefreshResults() {
  if (typeof batchRefreshResultsByChannelId === 'undefined' || !batchRefreshResultsByChannelId || batchRefreshResultsByChannelId.size === 0) {
    return;
  }
  const keys = Array.from(batchRefreshResultsByChannelId.keys());
  batchRefreshResultsByChannelId.clear();
  keys.forEach((key) => {
    renderChannelBatchRefreshResult(key);
  });
}

async function copyChannelLastRequestFailure(btn) {
  const lastRequest = btn && btn.closest ? btn.closest('.ch-last-request') : null;
  const pre = lastRequest && lastRequest.querySelector ? lastRequest.querySelector('.ch-last-request__detail pre') : null;
  const text = pre ? pre.textContent : '';
  if (!text) return;

  try {
    if (window.copyToClipboard) {
      await window.copyToClipboard(text);
    } else if (typeof navigator !== 'undefined' && navigator.clipboard && navigator.clipboard.writeText) {
      await navigator.clipboard.writeText(text);
    } else {
      throw new Error('copy failed');
    }
    const originalText = btn.textContent;
    btn.textContent = window.t('channels.batchRefreshCopied');
    setTimeout(() => { btn.textContent = originalText; }, 1500);
  } catch (error) {
    console.error('Copy last request failure failed', error);
    if (window.showError) window.showError(window.t('channels.keyCopyFailed'));
  }
}
function buildEffectivePriorityHtml(channel) {
  const basePriority = channel.priority;
  const priorityLabel = window.t('channels.table.priority');
  const healthLabel = window.t('channels.stats.healthScoreLabel');
  const channelId = Number(channel.id) || 0;
  const basePriorityValue = normalizeInlineChannelValue('priority', basePriority, 0);
  const baseRow = buildInlineChannelEditorRow(channelId, 'priority', basePriorityValue, priorityLabel);

  if (channel.effective_priority === undefined || channel.effective_priority === null) {
    const title = `${priorityLabel}: ${basePriority}`;
    return `<div class="ch-priority-stack" title="${title.replace(/"/g, '&quot;')}">${baseRow}</div>`;
  }

  const effPriority = formatHealthScoreDisplay(channel.effective_priority);
  const diff = channel.effective_priority - basePriority;
  const isConsistent = Math.abs(diff) < 0.1;

  const successRateText = channel.success_rate !== undefined
    ? window.t('channels.stats.successRate', { rate: (channel.success_rate * 100).toFixed(1) + '%' })
    : '';

  const tooltipParts = [
    `${priorityLabel}: ${basePriority}`,
    `${healthLabel}: ${effPriority}`
  ];
  if (successRateText) {
    tooltipParts.push(successRateText);
  }
  const title = tooltipParts.join(' | ');

  const healthValueClass = isConsistent
    ? 'ch-priority-value ch-priority-health-good'
    : 'ch-priority-value ch-priority-health-bad';

  const rows = [baseRow];
  if (!isConsistent) {
    rows.push(buildPriorityRow('ch-priority-health', healthValueClass, effPriority));
  }
  return `<div class="ch-priority-stack" title="${title.replace(/"/g, '&quot;')}">${rows.join('')}</div>`;
}

/**
 * @brief 渲染渠道列表权重列的行内编辑器
 * @param channel 渠道列表项
 * @return 权重单元格 HTML；自动权重（0）留空，编辑时提示按启用 Key 数计算的权重
 */
function buildChannelWeightHtml(channel) {
  const channelId = Number(channel.id) || 0;
  const weight = normalizeInlineChannelValue('weight', channel.weight, 0);
  const autoCount = Math.max(Number(channel.key_count) || 0, 1);
  const title = weight > 0 ? window.t('channels.weightHint') : window.t('channels.weightAutoTitle', { count: autoCount });
  const autoHint = window.t('channels.weightAutoCurrent', { count: autoCount });
  const row = buildInlineChannelEditorRow(channelId, 'weight', weight, window.t('channels.weight'), autoCount);
  return `<div class="ch-priority-stack" title="${escapeChannelRefreshText(title)}">${row}<span class="ch-weight-auto-hint">${escapeChannelRefreshText(autoHint)}</span></div>`;
}

/**
 * @brief 渠道列表可行内编辑的数值字段
 * @details 服务端值以整数截断并夹到合法区间后显示；用户输入须为区间内整数，否则回滚。权重 0 表示自动，输入框显示为空
 */
const INLINE_CHANNEL_FIELDS = {
  priority: { min: CHANNEL_PRIORITY_MIN, max: CHANNEL_PRIORITY_MAX, successKey: 'channels.priorityUpdateSuccess', failedKey: 'channels.priorityUpdateFailed', invalidKey: 'channels.priorityInvalid' },
  weight: { min: 0, max: CHANNEL_WEIGHT_MAX, successKey: 'channels.weightUpdateSuccess', failedKey: 'channels.weightUpdateFailed', invalidKey: 'channels.weightInvalid' }
};

/**
 * @brief 规整行内编辑字段的输入值
 * @param field 字段名，取 INLINE_CHANNEL_FIELDS 的键
 * @param value 原始值；空串按 0 处理（权重即自动）
 * @param fallback 原始值非有限数时使用的值
 * @return 截断为整数并夹到字段区间内的值
 */
function normalizeInlineChannelValue(field, value, fallback) {
  const { min, max } = INLINE_CHANNEL_FIELDS[field];
  const fallbackValue = Number.isFinite(Number(fallback)) ? Number(fallback) : 0;
  const num = Number(value);
  if (!Number.isFinite(num)) return Math.trunc(fallbackValue);
  return Math.max(min, Math.min(max, Math.trunc(num)));
}

/**
 * @brief 行内编辑字段在输入框中的显示文本
 * @param field 字段名
 * @param value 已规整的值
 * @return 权重 0 返回空串以显示自动模式，其余为数字文本
 */
function formatInlineChannelValue(field, value) {
  return field === 'weight' && value === 0 ? '' : String(value);
}

/**
 * @brief 渲染优先级/权重共用的行内数值编辑器
 * @param channelId 渠道 ID；非正数或只读模式时输入框禁用
 * @param field 字段名
 * @param value 已规整的当前值
 * @param label 输入框无障碍标签（未转义）
 * @param autoCount 权重留空时显示的自动权重，优先级不传
 * @return 编辑器行 HTML
 */
function buildInlineChannelEditorRow(channelId, field, value, label, autoCount) {
  const { min, max } = INLINE_CHANNEL_FIELDS[field];
  const disabledAttr = channelId > 0 && !isTokenChannelsReadOnly() ? '' : ' disabled';
  const autoLabel = field === 'weight'
    ? `<span class="ch-weight-auto-label">${escapeChannelRefreshText(window.t('channels.weightAutoPlaceholder'))}<sup>${autoCount}</sup></span>`
    : '';
  return `<div class="ch-priority-row ch-priority-base">
    <div class="ch-priority-editor-wrap" data-channel-id="${channelId}">
      <div class="ch-priority-editor">
        <input class="ch-priority-input" type="number" min="${min}" max="${max}" step="1" value="${formatInlineChannelValue(field, value)}" data-channel-id="${channelId}" data-field="${field}" data-original-value="${value}" aria-label="${escapeChannelRefreshText(label)}"${autoLabel ? ' placeholder=" "' : ''}${disabledAttr}>
        ${autoLabel}
      </div>
      <div class="ch-priority-hint" aria-hidden="true">${escapeChannelRefreshText(window.t('channels.priorityEditHint'))}</div>
    </div>
  </div>`;
}

function setInlineChannelSaving(input, saving) {
  const editorWrap = input && input.closest ? input.closest('.ch-priority-editor-wrap') : null;
  if (!editorWrap) return;
  editorWrap.classList.toggle('is-saving', saving);
  editorWrap.querySelectorAll('button, input').forEach((el) => {
    el.disabled = saving;
  });
}

/**
 * @brief 保存成功后同步本地渠道列表缓存中的字段
 * @param channelId 渠道 ID
 * @param field 字段名
 * @param value 新值
 * @note 修改共享的 channels / filteredChannels；优先级变化时动态优先级随之平移
 */
function updateLocalChannelField(channelId, field, value) {
  const updateList = (list) => {
    if (!Array.isArray(list)) return;
    list.forEach((channel) => {
      if (Number(channel && channel.id) !== channelId) return;
      if (field === 'priority' && channel.effective_priority !== undefined && channel.effective_priority !== null) {
        const effectiveOffset = Number(channel.effective_priority) - normalizeInlineChannelValue('priority', channel.priority, 0);
        if (Number.isFinite(effectiveOffset)) {
          channel.effective_priority = value + effectiveOffset;
        }
      }
      channel[field] = value;
    });
  };
  if (typeof channels !== 'undefined') updateList(channels);
  if (typeof filteredChannels !== 'undefined') updateList(filteredChannels);
}

/**
 * @brief 提交单个渠道的优先级或权重
 * @param channelId 渠道 ID
 * @param field 字段名
 * @param value 新值
 * @return 接口失败时 reject，错误信息来自服务端
 */
function requestInlineChannelUpdate(channelId, field, value) {
  const body = field === 'priority'
    ? { updates: [{ id: channelId, priority: value }] }
    : { channel_ids: [channelId], weight: value };
  return fetchDataWithAuth(field === 'priority' ? '/admin/channels/batch-priority' : '/admin/channels/batch-advanced', {
    method: 'POST',
    headers: {
      'Content-Type': 'application/json'
    },
    body: JSON.stringify(body)
  });
}

/**
 * @brief 恢复行内编辑框到已保存的值
 * @param input 优先级或权重输入框
 */
function resetInlineChannelInput(input) {
  const field = input.dataset.field;
  input.value = formatInlineChannelValue(field, normalizeInlineChannelValue(field, input.dataset.originalValue, 0));
  input.classList.remove('is-dirty');
}

/**
 * @brief 保存行内编辑框的改动；值未变化时只清除脏状态
 * @param input 优先级或权重输入框
 * @return Promise<void>：成功后重渲染列表；输入非区间内整数、渠道已不存在或接口失败时回滚输入并提示错误
 */
async function saveInlineChannelValue(input) {
  if (!input || isTokenChannelsReadOnly()) return;
  const channelId = Number(input.dataset.channelId);
  if (!Number.isFinite(channelId) || channelId <= 0) return;

  const field = input.dataset.field;
  const config = INLINE_CHANNEL_FIELDS[field];
  const originalValue = normalizeInlineChannelValue(field, input.dataset.originalValue, 0);
  // 空串按 0 处理（权重即自动）；badInput 时 value 同为空串，须单独拦下。
  const nextValue = Number(input.value);
  if (input.validity.badInput || !Number.isInteger(nextValue) || nextValue < config.min || nextValue > config.max) {
    resetInlineChannelInput(input);
    if (window.showError) window.showError(window.t(config.invalidKey, { min: config.min, max: config.max }));
    return;
  }
  input.value = formatInlineChannelValue(field, nextValue);
  if (nextValue === originalValue) {
    input.classList.remove('is-dirty');
    return;
  }

  input.dataset.originalValue = String(nextValue);

  try {
    setInlineChannelSaving(input, true);
    const result = await requestInlineChannelUpdate(channelId, field, nextValue);
    if (result.not_found_count > 0) {
      throw new Error(window.t('channels.inlineUpdateNotFound'));
    }

    input.classList.remove('is-dirty');
    updateLocalChannelField(channelId, field, nextValue);
    if (typeof filterChannels === 'function') filterChannels();
    if (window.showSuccess) window.showSuccess(window.t(config.successKey));
  } catch (error) {
    console.error(`Update channel ${field} failed:`, error);
    input.dataset.originalValue = String(originalValue);
    resetInlineChannelInput(input);
    if (window.showError) {
      window.showError(error.message || window.t(config.failedKey));
    }
  } finally {
    setInlineChannelSaving(input, false);
  }
}

const CHANNEL_METRIC_ICONS = {
  clock: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><circle cx="12" cy="12" r="9"/><path d="M12 7v5l3 2"/></svg>',
  check: '<svg width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><path d="m5 12 5 5L20 7"/></svg>'
};

// 耗时、速度、成功率按 ui.js 统一四档着色（normal 即默认文字色）；不分级的值（请求数、消耗）保持中性色。
function channelMetricValueHtml(text, level = '') {
  const levelClass = level ? ` class="ch-metric__value--${level}"` : '';
  return `<b${levelClass}>${text}</b>`;
}

// 左侧行「标签 前值 / 后值」逐段输出，由 CSS subgrid 与另一行共用列宽，使斜杠跨行对齐；只有一个值时省略斜杠。
function channelMetricPairHtml(kind, title, labelHtml, [lead, trail]) {
  const tail = trail ? `<span class="ch-metric__sep">/</span>${trail}` : '';
  return `<span class="ch-metric ch-metric--${kind}" title="${escapeChannelRefreshText(title)}"><span class="ch-metric__label">${labelHtml}</span>${lead}${tail}</span>`;
}

/**
 * 健康度列的指标网格：左侧「首字 x / y」「请求 n次 / 成功率」（图标标出行首），右列速度、消耗（单位自明，不加图标）；缺项时其余项留在原列以保持跨行对齐。
 * 统计窗口内没有调用时整块不渲染。
 */
function buildChannelMetricsHtml(stats) {
  if (!stats) return '';
  const successCount = Number.isFinite(Number(stats.success)) ? Number(stats.success) : 0;
  const failureCount = Number.isFinite(Number(stats.error)) ? Number(stats.error) : 0;
  const total = successCount + failureCount;
  if (total <= 0) return '';

  const items = [];
  const seconds = window.t('common.seconds');
  const avgFirstByte = stats.avgFirstByteTimeSeconds || 0;
  const avgDuration = stats.avgDurationSeconds || 0;
  if (avgFirstByte > 0 || avgDuration > 0) {
    const values = [];
    if (avgFirstByte > 0) {
      values.push(channelMetricValueHtml(`${avgFirstByte.toFixed(2)}${seconds}`, window.getFirstByteTimingLevel(avgFirstByte)));
    }
    if (avgDuration > 0) {
      values.push(channelMetricValueHtml(`${avgDuration.toFixed(2)}${seconds}`, window.getDurationTimingLevel(avgDuration)));
    }
    const label = avgFirstByte > 0 ? window.t('channels.stats.firstByte') : window.t('stats.tooltipDuration');
    items.push(channelMetricPairHtml('timing', window.t('channels.stats.timingTitle'), `${CHANNEL_METRIC_ICONS.clock}${escapeChannelRefreshText(label)}`, values));
  }
  if (Number.isFinite(stats.outputTokensPerSecond) && stats.outputTokensPerSecond > 0) {
    items.push(`<span class="ch-metric ch-metric--speed" title="${escapeChannelRefreshText(window.t('common.speedTitle'))}">${channelMetricValueHtml(stats.outputTokensPerSecond.toFixed(1), window.getSpeedLevel(stats.outputTokensPerSecond))} tok/s</span>`);
  }

  const rate = successCount / total;
  const callsTitle = window.t('channels.stats.callsTitle', { success: successCount, failure: failureCount });
  items.push(channelMetricPairHtml('calls', callsTitle, `${CHANNEL_METRIC_ICONS.check}${escapeChannelRefreshText(window.t('channels.stats.requests'))}`, [
    channelMetricValueHtml(escapeChannelRefreshText(window.t('channels.stats.requestCount', { count: total }))),
    channelMetricValueHtml(`${(rate * 100).toFixed(1)}%`, window.getSuccessRateLevel(rate))
  ]));

  // 缓存行按实际数据显示：协议声明无法判定渠道是否缓存，CodeBuddy 等上游同样声明 openai 且返回缓读。
  const usageLines = [
    `${window.t('channels.stats.input')} ${formatMetricNumber(stats.totalInputTokens)}`,
    `${window.t('channels.stats.output')} ${formatMetricNumber(stats.totalOutputTokens)}`
  ];
  if (stats.totalCacheReadInputTokens > 0) {
    usageLines.push(`${window.t('channels.stats.cacheRead')} ${formatMetricNumber(stats.totalCacheReadInputTokens)}`);
  }
  if (stats.totalCacheCreationInputTokens > 0) {
    usageLines.push(`${window.t('channels.stats.cacheCreate')} ${formatMetricNumber(stats.totalCacheCreationInputTokens)}`);
  }
  const costHtml = buildCostStackHtml(stats.totalCost, stats.effectiveCost, {
    tone: 'neutral',
    decimalPlaces: 2,
    inline: true
  });
  const tokenTotal = (Number(stats.totalInputTokens) || 0) + (Number(stats.totalOutputTokens) || 0);
  const usageValue = costHtml || `${channelMetricValueHtml(formatMetricNumber(tokenTotal))} tok`;
  items.push(`<span class="ch-metric ch-metric--usage" title="${escapeChannelRefreshText(usageLines.join(' · '))}">${usageValue}</span>`);

  return `<div class="ch-metrics">${items.join('')}</div>`;
}

function formatChannelRelativeTime(timestampMs, nowMs = Date.now()) {
  const ts = Number(timestampMs);
  if (!Number.isFinite(ts) || ts <= 0) return '';

  const seconds = Math.max(1, Math.floor((nowMs - ts) / 1000));
  if (seconds < 60) {
    return window.t('channels.lastSuccess.secondsAgo', { count: seconds });
  }

  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) {
    return window.t('channels.lastSuccess.minutesAgo', { count: minutes });
  }

  const hours = Math.floor(minutes / 60);
  if (hours < 24) {
    return window.t('channels.lastSuccess.hoursAgo', { count: hours });
  }

  const days = Math.floor(hours / 24);
  return window.t('channels.lastSuccess.daysAgo', { count: days });
}

// 最近一次请求：成功显示请求时间，失败显示错误码与详情；客户端取消（499）不展示。
function buildChannelLastRequestHtml(stats) {
  if (!stats) return '';

  const lastRequestAt = Number(stats.lastRequestAt || 0);
  const status = Number(stats.lastRequestStatus);
  if (lastRequestAt <= 0 || !Number.isFinite(status) || status <= 0 || status === 499) return '';
  if (status >= 200 && status < 300) {
    const text = window.t('channels.lastSuccess.succeededAt', { time: formatChannelRelativeTime(lastRequestAt) });
    return `<div class="ch-last-request ch-last-request--ok">${escapeChannelRefreshText(text)}</div>`;
  }

  const statusText = escapeChannelRefreshText(window.t('channels.lastSuccess.failedStatus', { status }));
  const relativeTime = formatChannelRelativeTime(lastRequestAt);
  const timeText = escapeChannelRefreshText(window.t('channels.lastSuccess.failedAt', { time: relativeTime }));
  const message = String(stats.lastRequestMessage || window.t('channels.lastSuccess.failedNoMessage'));
  const escapedMessage = escapeChannelRefreshText(message);
  return `<div class="ch-last-request">
    <span class="ch-last-request__time">${timeText}</span>
    <span class="ch-last-request__state">${statusText}</span>
    <details class="ch-last-request__detail">
      <summary>${escapeChannelRefreshText(window.t('channels.lastSuccess.detail'))}</summary>
      <div class="ch-last-request__panel">
        <pre>${escapedMessage}</pre>
        <button type="button" class="ch-last-request__copy" data-action="copy-last-request-failure">${escapeChannelRefreshText(window.t('common.copy'))}</button>
      </div>
    </details>
  </div>`;
}

function formatRemainingStatusTime(remainingMS, secondsKey, minutesKey, hoursMinutesKey, daysHoursKey) {
  const ms = Math.max(0, Number(remainingMS) || 0);
  if (ms <= 5 * 60 * 1000) {
    return window.t(secondsKey, { count: Math.ceil(ms / 1000) });
  }
  const totalMinutes = Math.ceil(ms / 60000);
  if (ms < 60 * 60 * 1000) {
    return window.t(minutesKey, { count: totalMinutes });
  }
  if (daysHoursKey && ms >= 48 * 60 * 60 * 1000) {
    return window.t(daysHoursKey, {
      days: Math.floor(totalMinutes / (24 * 60)),
      hours: Math.floor((totalMinutes % (24 * 60)) / 60)
    });
  }
  return window.t(hoursMinutesKey, {
    hours: Math.floor(totalMinutes / 60),
    minutes: totalMinutes % 60
  });
}

function formatCooldownRecoveryTime(remainingMS, daysHoursKey) {
  return formatRemainingStatusTime(
    remainingMS,
    'channels.status.secondsUntilRecovery',
    'channels.status.minutesUntilRecovery',
    'channels.status.hoursMinutesUntilRecovery',
    daysHoursKey
  );
}

function formatProtocolProbeRetryTime(remainingMS) {
  return formatRemainingStatusTime(
    remainingMS,
    'channels.status.secondsUntilRetry',
    'channels.status.minutesUntilRetry',
    'channels.status.hoursMinutesUntilRetry'
  );
}

function formatOAuthUsagePercent(value) {
  const percent = Math.min(100, Math.max(0, Number(value) || 0));
  return Number.isInteger(percent) ? String(percent) : percent.toFixed(1).replace(/\.0$/, '');
}

// 累计标准成本按美元显示，与渠道日消费同一形状，无需本地化前缀。
function formatOAuthCostMicroUSD(microUSD) {
  return `$${(microUSD / 1_000_000).toFixed(1)}`;
}

// 不足 $0.1 的成本没有参考价值，金额与外推的预估都不显示；预估只在有已用金额时出现。
function formatOAuthAccumulatedCost(standardCostMicroUSD) {
  const microUSD = Number(standardCostMicroUSD);
  if (!Number.isFinite(microUSD) || microUSD < 100_000) return '';
  return formatOAuthCostMicroUSD(microUSD);
}

/**
 * @brief 已用比例达到 1% 时按累计标准成本外推总额度，避免低用量放大采样误差
 * @param standardCostMicroUSD 累计标准成本，单位为微美元
 * @param remainingPercent 上游剩余额度百分比，使用未舍入的采样值
 * @return 美元总额度文案；成本无效或已用不足 1% 时返回空串
 */
function formatOAuthEstimatedTotalCost(standardCostMicroUSD, remainingPercent) {
  const microUSD = Number(standardCostMicroUSD);
  const remaining = Number(remainingPercent);
  if (!Number.isFinite(microUSD) || microUSD <= 0 || !Number.isFinite(remaining) || remaining > 99) {
    return '';
  }
  const usedRatio = 1 - Math.max(0, remaining) / 100;
  const estimatedMicroUSD = microUSD / usedRatio;
  if (!Number.isFinite(estimatedMicroUSD)) return '';
  return formatOAuthCostMicroUSD(estimatedMicroUSD);
}

// 累计成本按上游窗口标识（limit_name|kind）取用：同一时长可能对应多个互不相干的窗口。
function oauthAccumulatedCostByKey(quotaCostUsage, key) {
  const windows = Array.isArray(quotaCostUsage?.windows) ? quotaCostUsage.windows : [];
  const match = windows.find(item => item?.key === key);
  return match ? match.standard_cost_microusd : null;
}

function formatOAuthUsageResetAt(resetAt) {
  const timestamp = Number(resetAt);
  if (!Number.isFinite(timestamp) || timestamp <= 0) return '';
  const date = new Date(timestamp * 1000);
  if (Number.isNaN(date.getTime())) return '';
  const pad = value => String(value).padStart(2, '0');
  return `${pad(date.getMonth() + 1)}/${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

function formatOAuthUsageWindowDuration(seconds) {
  const duration = Math.max(0, Number(seconds) || 0);
  const day = 24 * 60 * 60;
  if (duration >= 28 * day && duration <= 31 * day) return window.t('channels.oauth.usageMonthly');
  if (duration === 7 * day) return window.t('channels.oauth.usageWeekly');
  if (duration > 0 && duration % day === 0) {
    return window.t('channels.oauth.usageDays', { count: duration / day });
  }
  if (duration > 0 && duration % (60 * 60) === 0) {
    return window.t('channels.oauth.usageHours', { count: duration / (60 * 60) });
  }
  return window.t('channels.oauth.usageQuota');
}

function orderCodexUsageWindows(windows) {
  const groupOrder = new Map();
  windows.forEach((windowInfo, index) => {
    const key = String(windowInfo?.limit_name || '').trim().toLowerCase() || 'codex';
    if (!groupOrder.has(key)) groupOrder.set(key, index);
  });
  const kindOrder = { primary: 0, secondary: 1 };
  return [...windows].sort((left, right) => {
    const leftName = String(left?.limit_name || '').trim().toLowerCase() || 'codex';
    const rightName = String(right?.limit_name || '').trim().toLowerCase() || 'codex';
    const groupDelta = (groupOrder.get(leftName) ?? 0) - (groupOrder.get(rightName) ?? 0);
    if (groupDelta !== 0) return groupDelta;
    return (kindOrder[String(left?.kind || '').trim().toLowerCase()] ?? 2) -
      (kindOrder[String(right?.kind || '').trim().toLowerCase()] ?? 2);
  });
}

function formatOAuthUsageLimitName(limitName) {
  const normalized = String(limitName || '').trim().toLowerCase();
  if (!normalized || normalized === 'codex') return '';
  if (normalized === 'gemini models') return 'Gemini';
  // Z.ai 的 token 窗口只有时长有信息量，时长已单独渲染，避免出现「five_hour 5小时」。
  if (normalized === 'five_hour' || normalized === 'weekly' || normalized === 'monthly' || normalized === 'rolling') return '';
  if (normalized === 'mcp_limit') return 'MCP';
  if (normalized === 'included') return window.t('channels.cursor.usageMonthlyLimit');
  if (normalized === 'api') return window.t('channels.cursor.usageOtherModels');
  if (normalized === 'auto') return window.t('channels.cursor.usageCursorModels');
  if (normalized === 'claude and gpt models') return 'Claude';
  return String(limitName).trim();
}

function formatOAuthUsageError(value) {
  const raw = String(value || '').trim();
  if (!raw) return '';
  let payload;
  try {
    payload = JSON.parse(raw);
  } catch (_) {
    return raw;
  }
  if (typeof payload === 'string') return payload.trim() || raw;
  if (!payload || typeof payload !== 'object' || Array.isArray(payload)) return raw;

  const nested = payload.error && typeof payload.error === 'object' ? payload.error : null;
  const code = String(
    (typeof payload.error === 'string' ? payload.error : '') ||
    nested?.code || nested?.type || payload.code || payload.type || ''
  ).trim();
  const description = String(
    payload.error_description || nested?.message || payload.message || payload.description || ''
  ).trim();
  return description || code || raw;
}

// 剩余额度分级，与令牌限额进度条一致：剩余 ≤20% 告急，用尽为空
function oauthUsageLevel(remainingPercent) {
  if (remainingPercent > 20) return 'high';
  if (remainingPercent > 0) return 'low';
  return 'empty';
}

function orderCursorUsageWindows(windows) {
  const order = { auto: 0, api: 1, included: 2 };
  return [...windows].sort((left, right) => {
    const leftOrder = order[String(left?.limit_name || '').trim().toLowerCase()] ?? 3;
    const rightOrder = order[String(right?.limit_name || '').trim().toLowerCase()] ?? 3;
    return leftOrder - rightOrder;
  });
}

/**
 * @brief 隐藏 Cursor 与额度进度条重复的用量提示。
 * @param value 上游额度提示。
 * @return 非重复提示；用量百分比和额度用尽提示返回空字符串。
 */
function formatCursorUsageNotice(value) {
  const message = String(value || '').trim();
  if (message.toLowerCase() === "you've hit your usage limit" ||
      /^you've used \d+(?:\.\d+)?% of your included usage$/i.test(message)) {
    return '';
  }
  return message;
}

const QUOTA_ACTION_ICONS = {
  checkin: '<svg class="ch-oauth-usage__action-icon" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><rect x="3" y="4" width="18" height="17" rx="2"/><path d="M16 2v4M8 2v4M3 10h18"/><path d="m9 15.5 2 2 4-4"/></svg>',
  loading: '<svg class="ch-oauth-usage__action-icon" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><path d="M21 12a9 9 0 1 1-6.22-8.56"/></svg>'
};

// 签到是浮在额度区域正中的图标按钮（不占行），文字作为悬停提示与可访问名称；进行中换成转圈图标。
function buildQuotaActionButton(action, channelID, icon, text, { disabled = false, busy = false } = {}) {
  const label = escapeChannelRefreshText(text);
  return `<button type="button" class="ch-oauth-usage__action channel-action-btn" data-action="${action}" data-channel-id="${channelID}"${disabled || busy ? ' disabled' : ''}${busy ? ' aria-busy="true"' : ''} title="${label}" aria-label="${label}">${QUOTA_ACTION_ICONS[busy ? 'loading' : icon]}</button>`;
}

// 额度文字本身就是操作入口：限额行点击刷新、「可重置 N 次」点击重置，确认框由点击处理弹出。
function buildQuotaTextTrigger(action, channelID, contentHtml, { className = '', title = '', disabled = false, busy = false, attrs = '' } = {}) {
  const titleAttr = title ? ` title="${escapeChannelRefreshText(title)}"` : '';
  return `<button type="button" class="ch-oauth-usage__trigger${className ? ` ${className}` : ''} channel-action-btn" data-action="${action}" data-channel-id="${channelID}"${attrs}${titleAttr}${disabled || busy ? ' disabled' : ''}${busy ? ' aria-busy="true"' : ''}>${contentHtml}</button>`;
}

// refresh 描述额度单元格的刷新入口：{ action, channelID, disabled }。
function buildQuotaRefreshTrigger(refresh, contentHtml, { className = '', title = window.t('channels.quotaRefreshHint'), attrs = '' } = {}) {
  return buildQuotaTextTrigger(refresh.action, refresh.channelID, contentHtml, {
    className,
    title,
    disabled: refresh.disabled,
    attrs
  });
}

// 尚无额度数据时占位符承担刷新入口。
function buildQuotaRefreshPlaceholder(refresh) {
  const hint = window.t('channels.quotaRefreshHint');
  return buildQuotaRefreshTrigger(refresh, '—', {
    className: 'ch-cell-empty',
    attrs: ` aria-label="${escapeChannelRefreshText(hint)}"`
  });
}

function buildQuotaRefreshErrorHtml(refresh, message) {
  return buildQuotaRefreshTrigger(refresh, escapeChannelRefreshText(message), {
    className: 'ch-oauth-usage__error',
    title: `${message}\n${window.t('channels.quotaRefreshHint')}`
  });
}

function buildQuotaLoadingHtml(text) {
  return `<div class="ch-oauth-usage__loading" role="status">${QUOTA_ACTION_ICONS.loading}${escapeChannelRefreshText(text)}</div>`;
}

/**
 * @brief 使用公共签到文案生成按钮，并与额度变更状态互斥。
 * @param action 事件委托识别的签到动作。
 * @param channelID 按钮绑定的渠道 ID。
 * @param state 当前渠道额度与签到请求状态。
 * @param checkedIn 今天是否已签到；undefined 使用通用签到文案。
 * @return 返回包含状态与禁用属性的按钮 HTML。
 */
function buildOAuthCheckinButton(action, channelID, state = {}, checkedIn) {
  const loading = state?.checkin_status === 'loading';
  const disabled = state?.status === 'loading' || state?.reset_status === 'loading';
  const text = loading
    ? window.t('channels.oauth.checkinRunning')
    : window.t(checkedIn === true ? 'channels.oauth.checkedIn'
      : checkedIn === false ? 'channels.oauth.notCheckedIn' : 'channels.oauth.checkin');
  return buildQuotaActionButton(action, channelID, 'checkin', text, { disabled, busy: loading });
}

// 空单元格占位：额度/运行表现列无内容时保持列对齐。
const CHANNEL_EMPTY_CELL_HTML = '<span class="ch-cell-empty" aria-hidden="true">—</span>';

/**
 * @brief 为签到结果生成与管理账户一致的摘要结构。
 * @param text 需要展示的纯文本状态。
 * @return 返回已转义的摘要 HTML；文本为空时返回空字符串。
 */
function buildCheckinSummaryHtml(text) {
  return text ? `<div class="ch-oauth-usage__credits-summary" role="status">${escapeChannelRefreshText(text)}</div>` : '';
}

function supportsManualCodeBuddyCheckin(channel) {
  return channel?.auth_type === 'codebuddy_oauth' && !channel.codebuddy_enterprise;
}

function formatChannelProviderCheckin(profile, result) {
  const view = typeof module !== 'undefined' && module.exports ? require('./provider-checkin.js') : window.ProviderCheckin;
  return view.formatProviderCheckin(profile, result, window.t);
}

function buildOAuthCheckinFeedback(message, error) {
  if (!message) return '';
  const safe = escapeChannelRefreshText(message);
  return `<div class="ch-oauth-usage__${error ? 'error' : 'notice'}" role="status" title="${safe}">${safe}</div>`;
}

/**
 * @brief 统一生成 Qoder、CodeBuddy 与 Loomy 签到状态和操作入口。
 * @param channel 包含认证类型及持久签到日的渠道快照。
 * @param state 本地请求状态及本次操作确认的签到日。
 * @return 返回签到区域 HTML；不支持签到的类型返回空字符串。
 * @details Loomy 按 UTC+8 合并持久与临时签到日；无余额快照仍显示状态，已签到保留补做任务入口。
 */
function buildOAuthUsageCheckinHtml(channel, state = {}) {
  if (channel?.auth_type === 'qoder_oauth') {
    const plan = state.data?.plan_type || channel.oauth_usage?.plan_type;
    if (channel.qoder_international && plan?.toLowerCase() === 'free') return '';
    const loading = state.checkin_status === 'loading';
    const manual = buildQuotaActionButton('checkin-qoder', channel.id, 'checkin', window.t('channels.qoder.checkin'), { busy: loading, disabled: loading });
    const message = state.checkin_status === 'error' ? state.checkin_error :
      state.checkin_status === 'ready' ? formatChannelProviderCheckin('qoder', state.checkin_data) : '';
    const notice = buildOAuthCheckinFeedback(message, state.checkin_status === 'error');
    const install = state.checkin_result === 'missing_component' ? `<button type="button" class="ch-oauth-usage__trigger channel-action-btn" data-action="install-qoder-umid" data-channel-id="${channel.id}">${escapeChannelRefreshText(window.t('channels.qoder.install'))}</button>` : '';
    return `${manual}${notice}${install}`;
  }

  if (channel?.auth_type === 'codebuddy_oauth') {
    if (!supportsManualCodeBuddyCheckin(channel)) return '';
    const error = state.checkin_status === 'error' || state.checkin_result === 'failed';
    const message = state.checkin_status === 'ready' ? formatChannelProviderCheckin('codebuddy', state.checkin_data) :
      state.checkin_status === 'error' ? state.checkin_error : '';
    return `${buildOAuthCheckinFeedback(message, error)}${buildOAuthCheckinButton('checkin-codebuddy', channel.id, state)}`;
  }

  if (channel?.auth_type !== 'loomy_session') return '';
  const today = loomyBusinessDay();
  const checkedIn = state.checkin_day === today || channel.loomy_last_checkin_day === today;
  const status = window.t(checkedIn ? 'channels.oauth.checkedIn' : 'channels.oauth.notCheckedIn');
  const error = state.checkin_status === 'error';
  const message = error ? String(state.checkin_error || '').trim() :
    state.checkin_status === 'ready' && state.checkin_day === today ? state.checkin_notice : '';
  return `${buildCheckinSummaryHtml(status)}${buildOAuthCheckinFeedback(message, error)}${buildOAuthCheckinButton('checkin-loomy', channel.id, state, checkedIn)}`;
}

/**
 * @brief 使用北京时间确定 Loomy 今日签到状态的业务日期。
 * @return 返回当前 UTC+8 日期，格式 YYYY-MM-DD。
 */
function loomyBusinessDay() {
  return new Date(Date.now() + 8 * 60 * 60 * 1000).toISOString().slice(0, 10);
}

const OAUTH_RESET_CREDIT_ICON = '<svg class="ch-oauth-usage__credit-icon" width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true" focusable="false"><rect x="1.75" y="3.25" width="12.5" height="9.5" rx="1.75" stroke="currentColor" stroke-width="1.3"/><path d="M1.75 6.25H14.25M4.5 10H7" stroke="currentColor" stroke-width="1.3" stroke-linecap="round"/></svg>';

function buildResetCreditCountTrigger(action, channelID, count, { disabled = false, busy = false, attrs = '' } = {}) {
  const text = busy
    ? window.t('channels.oauth.resettingQuota')
    : window.t('channels.oauth.resetCredits', { count });
  return buildQuotaTextTrigger(action, channelID, escapeChannelRefreshText(text), {
    className: 'ch-oauth-usage__credit-count',
    title: window.t('channels.oauth.resetQuota'),
    disabled,
    busy,
    attrs
  });
}

/**
 * @brief 展示持有的 Claude 重置次数和到期时间，不在本地预判兑换资格。
 * @param channelID 渠道 ID。
 * @return 重置操作及实际执行反馈的 HTML；无次数与反馈时为空字符串。
 */
function buildAnthropicResetCreditsHtml(channelID) {
  const state = typeof getAnthropicResetCreditsState === 'function'
    ? getAnthropicResetCreditsState(channelID) : null;
  const loading = state?.status === 'loading';
  const resetting = state?.reset_status === 'loading';
  const message = state?.reset_error || state?.reset_feedback;
  const feedback = message ? `<div class="ch-oauth-usage__credits-summary" role="${state?.reset_status === 'reset' ? 'status' : 'alert'}">${escapeChannelRefreshText(message)}</div>` : '';
  if (state?.status !== 'ready') {
    if (state?.status !== 'error' && !feedback) return '';
    return `<div class="ch-oauth-usage__credits">${state?.status === 'error' ? `<div class="ch-oauth-usage__error" role="alert">${escapeChannelRefreshText(state.error)}</div>` : ''}${feedback}</div>`;
  }
  const data = state.data;
  const credits = data.credits.filter(credit => credit && typeof credit === 'object' &&
    (!credit.expires_at || Date.parse(credit.expires_at) > Date.now()));
  const total = credits.reduce((sum, credit) => sum + Math.max(0, Number(credit.resets_left) || 0), 0);
  if (total <= 0) return feedback ? `<div class="ch-oauth-usage__credits">${feedback}</div>` : '';
  const primary = credits[0];
  const expiryText = primary?.expires_at
    ? window.t('channels.oauth.resetCreditExpires', { time: formatXAIUsageReset(primary.expires_at) })
    : window.t('channels.oauth.resetCreditExpiresUnknown');
  const details = credits.map(credit => {
    const time = credit.expires_at ? formatXAIUsageReset(credit.expires_at) : '';
    return `${String(credit.label || '')}: ${Math.max(0, Number(credit.resets_left) || 0)}${time ? ` · ${window.t('channels.oauth.resetCreditExpires', { time })}` : ''}`;
  }).join('\n');
  return `<div class="ch-oauth-usage__credits ch-oauth-usage__credits--reset" role="status">
    <div class="ch-oauth-usage__credits-summary">
      ${OAUTH_RESET_CREDIT_ICON}
      ${buildResetCreditCountTrigger('reset-anthropic-quota', channelID, total, { disabled: loading, busy: resetting })}
      <span class="ch-oauth-usage__credit-expiry" title="${escapeChannelRefreshText(details)}">${escapeChannelRefreshText(expiryText)}</span>
    </div>
    ${feedback}
  </div>`;
}

/**
 * @brief 格式化仍未到期的 Codex 重置券日期。
 * @param expiresAt 上游到期时间。
 * @return 本地日期及其时间戳；缺失、无效或已到期时返回 null。
 */
function formatCodexResetCreditExpiry(expiresAt) {
  if (typeof expiresAt !== 'string') return null;
  const date = new Date(expiresAt);
  if (Number.isNaN(date.getTime()) || date.getTime() <= Date.now()) return null;
  const pad = value => String(value).padStart(2, '0');
  return {
    timestamp: date.getTime(),
    text: `${pad(date.getMonth() + 1)}/${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`
  };
}

/**
 * @brief 展示可用的 Codex 重置券，确认时优先显示最早的有限到期日期。
 * @param data OAuth 额度快照。
 * @param state 当前重置状态。
 * @param channelID 渠道 ID。
 * @return 重置券操作 HTML；没有可用券时为空字符串。
 */
function buildCodexResetCreditsHtml(data, state, channelID) {
  const resetCredits = data?.rate_limit_reset_credits || {};
  const rawCount = Number(resetCredits.available_count);
  const normalizedCount = Number.isInteger(rawCount) && rawCount > 0 ? rawCount : 0;
  const hasCreditList = Array.isArray(resetCredits.credits);
  const credits = hasCreditList ? resetCredits.credits : [];
  const permanentCount = credits.filter(credit => credit?.expires_at === null).length;
  const expiries = credits
    .map(credit => formatCodexResetCreditExpiry(credit?.expires_at))
    .filter(Boolean)
    .sort((left, right) => left.timestamp - right.timestamp);
  const availableCount = hasCreditList ? Math.min(normalizedCount, expiries.length + permanentCount) : normalizedCount;
  if (availableCount <= 0) return '';
  const visibleExpiries = expiries.slice(0, availableCount);
  const permanentText = permanentCount > 0 && visibleExpiries.length < availableCount
    ? window.t('channels.oauth.resetCreditNoExpiry') : '';
  const earliest = visibleExpiries[0]?.text || permanentText;
  const resetting = state?.reset_status === 'loading';
  const stale = state?.reset_status === 'stale';
  const resetError = String(state?.reset_error || '').trim();
  const expiryText = visibleExpiries.length > 0
    ? window.t('channels.oauth.resetCreditExpires', {
        time: visibleExpiries.map(expiry => expiry.text).join('、')
      })
    : permanentText || window.t('channels.oauth.resetCreditExpiresUnknown');
  // 已购 Credit 的累计标准成本与重置次数同属额度信息，合并到同一行
  const creditCost = formatOAuthAccumulatedCost(data?.quota_cost_usage?.credit_standard_cost_microusd);
  const metaText = [
    expiryText,
    visibleExpiries.length > 0 ? permanentText : '',
    creditCost ? window.t('channels.oauth.codexCreditCostShort', { cost: creditCost }) : ''
  ].filter(Boolean).join(' · ');
  const escapedMetaText = escapeChannelRefreshText(metaText);
  return `<div class="ch-oauth-usage__credits ch-oauth-usage__credits--reset">
    <div class="ch-oauth-usage__credits-summary">
      ${OAUTH_RESET_CREDIT_ICON}
      ${buildResetCreditCountTrigger('reset-codex-quota', channelID, availableCount, {
        disabled: stale,
        busy: resetting,
        attrs: ` data-reset-count="${availableCount}" data-reset-expiry="${escapeChannelRefreshText(earliest)}"`
      })}
      <span class="ch-oauth-usage__credit-expiry" title="${escapedMetaText}">${escapedMetaText}</span>
    </div>
    ${resetError ? `<div class="ch-oauth-usage__error" role="status">${escapeChannelRefreshText(resetError)}</div>` : ''}
  </div>`;
}

function formatXAIUsagePercent(value) {
  if (value === null || value === undefined || value === '' || !Number.isFinite(Number(value))) return '--';
  const percent = Math.min(100, Math.max(0, Number(value)));
  return `${Number.isInteger(percent) ? percent : percent.toFixed(2).replace(/0+$/, '').replace(/\.$/, '')}%`;
}

function formatXAIUsageMoney(cents) {
  if (cents === null || cents === undefined || cents === '' || !Number.isFinite(Number(cents))) return '--';
  return `US$${(Math.round(Number(cents)) / 100).toFixed(2)}`;
}

function formatXAIUsageReset(resetAt) {
  const date = new Date(String(resetAt || '').trim());
  if (Number.isNaN(date.getTime())) return '';
  const pad = value => String(value).padStart(2, '0');
  return `${pad(date.getMonth() + 1)}/${pad(date.getDate())} ${pad(date.getHours())}:${pad(date.getMinutes())}`;
}

function xaiUsageNumber(value) {
  if (value === null || value === undefined || value === '') return null;
  const number = Number(value);
  return Number.isFinite(number) ? number : null;
}

function buildXAIUsageInlineRow(refresh, label, value) {
  return `<div class="ch-oauth-usage__window">
    <div class="ch-oauth-usage__meta">${buildQuotaRefreshTrigger(refresh, `
      <span class="ch-oauth-usage__label">${escapeChannelRefreshText(label)}</span>
      <span class="ch-oauth-usage__details">
        <span class="ch-oauth-usage__percent">${escapeChannelRefreshText(value)}</span>
      </span>`, { title: `${label}\n${window.t('channels.quotaRefreshHint')}` })}
    </div>
  </div>`;
}

function buildXAIUsageRow(refresh, label, usedPercent, amount, resetAt, accumulatedCostMicroUSD) {
  const percent = formatXAIUsagePercent(usedPercent);
  const reset = formatXAIUsageReset(resetAt);
  const accumulatedCost = formatOAuthAccumulatedCost(accumulatedCostMicroUSD);
  const numericUsed = xaiUsageNumber(usedPercent);
  const remaining = numericUsed !== null ? Math.min(100, Math.max(0, 100 - numericUsed)) : 0;
  const ariaLabel = numericUsed === null
    ? `${label}: ${window.t('channels.oauth.usageUsed', { percent })}`
    : window.t('channels.oauth.usageRemaining', {
      label,
      percent: formatOAuthUsagePercent(remaining)
    });
  return `<div class="ch-oauth-usage__window">
    <div class="ch-oauth-usage__meta">${buildQuotaRefreshTrigger(refresh, `
      <span class="ch-oauth-usage__heading">
        <span class="ch-oauth-usage__label">${escapeChannelRefreshText(label)}</span>
        ${accumulatedCost ? `<span class="ch-oauth-usage__amount">${escapeChannelRefreshText(accumulatedCost)}</span>` : ''}
      </span>
      <span class="ch-oauth-usage__details">
        <span class="ch-oauth-usage__percent">${escapeChannelRefreshText(window.t('channels.oauth.usageUsed', { percent }))}</span>
        ${amount ? `<span class="ch-oauth-usage__amount">${escapeChannelRefreshText(amount)}</span>` : ''}
        ${reset ? `<span class="ch-oauth-usage__reset">${escapeChannelRefreshText(window.t('channels.oauth.usageReset', { time: reset }))}</span>` : ''}
      </span>`, { title: `${label}\n${window.t('channels.quotaRefreshHint')}` })}
    </div>
    <div class="ch-oauth-usage__track" role="progressbar" aria-label="${escapeChannelRefreshText(ariaLabel)}" aria-valuemin="0" aria-valuemax="100"${numericUsed !== null ? ` aria-valuenow="${remaining}"` : ''}>
      <span class="ch-oauth-usage__fill ch-oauth-usage__fill--${oauthUsageLevel(remaining)}" style="width:${remaining}%"></span>
    </div>
  </div>`;
}

function buildXAIUsageRows(data, refresh) {
  const billing = data?.xai_billing || {};
  const rows = [];
  const plan = String(data?.plan_type || data?.subscription_tier || '').trim();
  if (plan) {
    rows.push(buildXAIUsageInlineRow(refresh, window.t('channels.oauth.usagePlan'), plan));
  }
  if (billing.weekly_present === true) {
    rows.push(buildXAIUsageRow(
      refresh,
      window.t('channels.oauth.usageWeekly'),
      billing.weekly_usage_percent,
      '',
      billing.weekly_reset_at,
      oauthAccumulatedCostByKey(data?.quota_cost_usage, 'xai|weekly')
    ));
  }
  const products = Array.isArray(billing.product_usage) ? billing.product_usage : [];
  for (const product of products) {
    rows.push(buildXAIUsageRow(
      refresh,
      window.t('channels.oauth.usageProduct', { product: String(product?.product || '') }),
      product?.usage_percent,
      '',
      ''
    ));
  }
  const onDemandCap = xaiUsageNumber(billing.on_demand_cap_cents);
  if (onDemandCap !== null && onDemandCap > 0) {
    const used = xaiUsageNumber(billing.on_demand_used_cents);
    const usedPercent = used !== null ? used * 100 / onDemandCap : null;
    rows.push(buildXAIUsageRow(
      refresh,
      window.t('channels.oauth.usageOnDemand'),
      usedPercent,
      `${formatXAIUsageMoney(billing.on_demand_used_cents)} / ${formatXAIUsageMoney(billing.on_demand_cap_cents)}`,
      ''
    ));
  } else {
    rows.push(buildXAIUsageInlineRow(
      refresh,
      window.t('channels.oauth.usageOnDemand'),
      window.t('channels.oauth.usageOnDemandDisabled')
    ));
  }
  const monthlyLimit = xaiUsageNumber(billing.monthly_limit_cents);
  const includedUsed = xaiUsageNumber(billing.included_used_cents);
  const monthlyPercent = monthlyLimit !== null && monthlyLimit > 0 && includedUsed !== null
    ? includedUsed * 100 / monthlyLimit
    : null;
  if (billing.monthly_present === true) {
    rows.push(buildXAIUsageRow(
      refresh,
      window.t('channels.oauth.usageMonthlyCredits'),
      monthlyPercent,
      `${formatXAIUsageMoney(billing.included_used_cents)} / ${formatXAIUsageMoney(billing.monthly_limit_cents)}`,
      billing.monthly_reset_at,
      oauthAccumulatedCostByKey(data?.quota_cost_usage, 'xai|monthly')
    ));
  }
  return rows;
}

function buildCodexPurchasedCreditsHtml(data) {
  const cost = formatOAuthAccumulatedCost(data?.quota_cost_usage?.credit_standard_cost_microusd);
  if (!cost) return '';
  const text = window.t('channels.oauth.codexPurchasedCreditCost', { cost });
  return `<div class="ch-oauth-usage__credits"><div class="ch-oauth-usage__credits-summary">${escapeChannelRefreshText(text)}</div></div>`;
}

function buildAntigravityCreditsHtml(credits) {
  if (!credits || typeof credits.balance !== 'number' || !Number.isFinite(credits.balance)) return '';
  const text = window.t('channels.oauth.antigravityCredits', { balance: credits.balance.toLocaleString() });
  return `<div class="ch-oauth-usage__credits"><div class="ch-oauth-usage__credits-summary">${escapeChannelRefreshText(text)}</div></div>`;
}

/**
 * @brief 渲染提供商共用的额度行、提示和进度条。
 * @param refresh 额度刷新触发器配置。
 * @param tooltipID 当前额度行唯一的提示节点 ID。
 * @param label 左侧额度名称。
 * @param amount 左侧金额或已用/总额文本，空值不显示。
 * @param value 右侧主要数值文本，空值不显示。
 * @param time 右侧重置时间文本，空值不显示。
 * @param detailLines 悬浮提示的纯文本行数组，空行被过滤。
 * @param ariaLabel 进度条的无障碍说明。
 * @param percent 可用百分比，裁剪到 0–100；null 表示未知。
 * @param level 进度条级别样式，空值按百分比推导。
 * @param showTrack 占比未知时是否仍显示不含数值的空轨道。
 * @return 返回已转义展示文本的额度行 HTML。
 * @details 解构参数描述同一额度行；未知百分比不生成虚假读数。
 */
function buildOAuthUsageWindowHtml({ refresh, tooltipID, label, amount, value, time, detailLines, ariaLabel, percent = null, level = '', showTrack = false }) {
  const id = escapeChannelRefreshText(tooltipID);
  // 积分额度缺少总额时仍保留统一轨道，但不伪造百分比或进度条读数。
  let track = showTrack ? '<div class="ch-oauth-usage__track" aria-hidden="true"></div>' : '';
  if (percent !== null) {
    const clamped = Math.min(100, Math.max(0, percent));
    track = `<div class="ch-oauth-usage__track" role="progressbar" aria-label="${escapeChannelRefreshText(ariaLabel)}" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${escapeChannelRefreshText(formatOAuthUsagePercent(clamped))}">
        <span class="ch-oauth-usage__fill ch-oauth-usage__fill--${level || oauthUsageLevel(clamped)}" style="width:${clamped}%"></span>
      </div>`;
  }
  return `<div class="ch-oauth-usage__window">
      <div class="ch-oauth-usage__meta">
        <span class="ch-oauth-usage__summary">${buildQuotaRefreshTrigger(refresh, `
          <span class="ch-oauth-usage__heading">
            <span class="ch-oauth-usage__label">${escapeChannelRefreshText(label)}</span>
            ${amount ? `<span class="ch-oauth-usage__amount">${escapeChannelRefreshText(amount)}</span>` : ''}
          </span>
          <span class="ch-oauth-usage__details">
            ${value ? `<span class="ch-oauth-usage__percent">${escapeChannelRefreshText(value)}</span>` : ''}
            ${time ? `<span class="ch-oauth-usage__reset">${escapeChannelRefreshText(time)}</span>` : ''}
          </span>`, { title: '', attrs: ` aria-describedby="${id}"` })}
          <span id="${id}" class="ch-oauth-usage__tooltip" role="tooltip">
            ${detailLines.filter(Boolean).map(line => `<span class="ch-oauth-usage__tooltip-line">${escapeChannelRefreshText(line)}</span>`).join('')}
            <span class="ch-oauth-usage__tooltip-hint">${escapeChannelRefreshText(window.t('channels.quotaRefreshHint'))}</span>
          </span>
        </span>
      </div>
      ${track}
    </div>`;
}

function oauthUsageTooltipID(prefix, channelID, index) {
  return `${prefix}-${String(channelID).replace(/[^a-zA-Z0-9_-]/g, '')}-${index}`;
}

/**
 * @brief 在公共完整积分布局与 CodeBuddy 原有余额摘要间按数据选择。
 * @param credits CodeBuddy 原生积分余额、已用、总额及无限额标志。
 * @param refresh 公共额度刷新配置。
 * @return 返回积分 HTML；余额不是有限数时返回空字符串。
 * @details 完整数据复用公共额度行，缺少已用或总额时保留已有摘要行为。
 */
function buildCodeBuddyCreditsHtml(credits, refresh) {
  const remain = Number(credits?.remain);
  if (!Number.isFinite(remain)) return '';
  if (credits?.unlimited || (Number.isFinite(credits?.total) && Number.isFinite(credits?.used))) {
    return buildOAuthCreditsHtml({ ...credits, remain }, refresh);
  }
  const text = window.t('channels.oauth.codeBuddyCredits', {
    remain: Math.max(0, remain).toLocaleString(undefined, { maximumFractionDigits: 2 })
  });
  return `<div class="ch-oauth-usage__credits"><div class="ch-oauth-usage__credits-summary">${buildQuotaRefreshTrigger(refresh, escapeChannelRefreshText(text))}</div></div>`;
}

/**
 * @brief 复用统一布局显示原生积分，不为缺失数据编造总额。
 * @param credits 原生积分余额、已用、总额及无限额标志。
 * @param refresh 公共额度刷新配置。
 * @param label 解构选项中的积分名称，默认 CodeBuddy 积分。
 * @param tooltipID 解构选项中的唯一提示 ID，默认根据渠道生成。
 * @param percent 解构选项中的显示百分比，绑定为 displayPercent；null 时根据可靠数据计算。
 * @return 返回完整积分行或无限额摘要 HTML。
 * @details 未知数值显示 —，负余额按零展示；永久积分可以指定满格，不伪造已用或总额。
 */
function buildOAuthCreditsHtml(credits, refresh, {
  label = window.t('channels.codebuddy.credits'),
  tooltipID = oauthUsageTooltipID('ch-codebuddy-credits-tooltip', refresh.channelID, 0),
  percent: displayPercent = null
} = {}) {
  /**
   * @brief 以当前地区格式显示积分，避免非必要小数影响读取。
   * @param value 已经确认有效的积分数值。
   * @return 返回最多两位小数的本地化文本。
   */
  const formatCredits = value => value.toLocaleString(undefined, { maximumFractionDigits: 2 });
  if (credits?.unlimited) {
    const text = window.t('channels.codebuddy.unlimitedCredits');
    return `<div class="ch-oauth-usage__credits"><div class="ch-oauth-usage__credits-summary">${buildQuotaRefreshTrigger(refresh, escapeChannelRefreshText(text))}</div></div>`;
  }
  const remain = Number.isFinite(credits?.remain) ? Math.max(0, credits.remain) : null;
  const total = Number.isFinite(credits?.total) ? credits.total : null;
  const used = Number.isFinite(credits?.used) ? credits.used : null;
  const totalText = total === null ? '—' : formatCredits(total);
  const usedText = used === null ? '—' : formatCredits(used);
  const remainingText = remain === null ? '—' : formatCredits(remain);
  const percent = displayPercent ?? (remain !== null && total !== null && used !== null
    ? (total > 0 ? remain / total * 100 : 0) : null);
  const usageText = window.t('channels.management.usage', { used: usedText, total: totalText });
  const availableText = percent === null ? '' : window.t('channels.management.available', {
    percent: formatOAuthUsagePercent(Math.min(100, Math.max(0, percent)))
  });
  return buildOAuthUsageWindowHtml({
    refresh,
    tooltipID,
    label,
    amount: `${usedText}/${totalText}`,
    value: remainingText,
    detailLines: [label, usageText, window.t('channels.management.remaining', { amount: remainingText }), availableText],
    ariaLabel: availableText,
    percent,
    showTrack: true
  });
}

function buildQoderUsageRows(credits, refresh) {
  if (!credits || !Number.isFinite(credits.remaining)) return [];
  const format = value => value.toLocaleString(undefined, { maximumFractionDigits: 2 });
  const label = [credits.plan, credits.unit].filter(Boolean).join(' · ') || 'Qoder';
  const percent = credits.total > 0 ? credits.remaining / credits.total * 100 : null;
  const buckets = Array.isArray(credits.buckets) ? credits.buckets : [];
  const details = buckets.filter(bucket => Number.isFinite(bucket.remaining)).map(bucket => `${bucket.kind}: ${format(bucket.remaining)} ${bucket.unit || credits.unit || ''}`);
  return [buildOAuthUsageWindowHtml({
    refresh,
    tooltipID: oauthUsageTooltipID('ch-qoder-credits-tooltip', refresh.channelID, 0),
    label,
    amount: Number.isFinite(credits.used) && credits.total > 0 ? `${format(credits.used)}/${format(credits.total)}` : '',
    value: format(credits.remaining),
    detailLines: [label, ...details],
    ariaLabel: label,
    percent
  })];
}

const OAUTH_USAGE_VISIBLE_WINDOWS = 2;
// 展开状态跨重渲染保留：列表在刷新额度、筛选后整体重建。
const expandedOAuthUsageChannels = new Set();

function oauthUsageWindowsToggleLabel(expanded, hiddenCount) {
  return expanded
    ? window.t('channels.oauthUsageLessWindows')
    : window.t('channels.oauthUsageMoreWindows', { count: hiddenCount });
}

function buildOAuthUsageRowsHtml(channelID, rows) {
  if (rows.length <= OAUTH_USAGE_VISIBLE_WINDOWS) return rows.join('');
  const hiddenCount = rows.length - OAUTH_USAGE_VISIBLE_WINDOWS;
  const expanded = expandedOAuthUsageChannels.has(Number(channelID));
  return `${rows.slice(0, OAUTH_USAGE_VISIBLE_WINDOWS).join('')}
    <div class="ch-oauth-usage__more"${expanded ? '' : ' hidden'}>${rows.slice(OAUTH_USAGE_VISIBLE_WINDOWS).join('')}</div>
    <button type="button" class="ch-oauth-usage__toggle channel-action-btn" data-action="toggle-oauth-usage-windows" data-channel-id="${channelID}" data-hidden-count="${hiddenCount}" aria-expanded="${expanded}">${escapeChannelRefreshText(oauthUsageWindowsToggleLabel(expanded, hiddenCount))}</button>`;
}

function toggleOAuthUsageWindows(btn) {
  const channelID = Number(btn.dataset.channelId);
  const expanded = !expandedOAuthUsageChannels.has(channelID);
  if (expanded) {
    expandedOAuthUsageChannels.add(channelID);
  } else {
    expandedOAuthUsageChannels.delete(channelID);
  }
  const more = btn.parentElement && btn.parentElement.querySelector('.ch-oauth-usage__more');
  if (more) more.hidden = !expanded;
  btn.setAttribute('aria-expanded', String(expanded));
  btn.textContent = oauthUsageWindowsToggleLabel(expanded, Number(btn.dataset.hiddenCount) || 0);
}


/**
 * @brief 按公共额度能力和当前操作状态渲染渠道额度区域。
 * @param channel 渠道及持久额度快照。
 * @return 返回额度 HTML；不支持额度或 Token 只读模式时返回空字符串。
 * @details 本地请求状态优先；Loomy 每日总额只使用当天数据，永久积分大于零显示满格，零或未知时隐藏。
 */
function buildOAuthUsageStatusHtml(channel) {
  if (!channelShowsOAuthUsage(channel) ||
      (typeof isTokenChannelsReadOnly === 'function' && isTokenChannelsReadOnly())) {
    return '';
  }
  if (channel.auth_type === 'codex_oauth' && channel.codex_requires_reauthorization) {
    return `<div class="ch-oauth-usage"><div class="ch-oauth-usage__error" role="alert">${escapeChannelRefreshText(window.t('channels.codex.requiresReauthorization'))}</div></div>`;
  }
  const liveState = typeof getOAuthUsageState === 'function' ? getOAuthUsageState(channel.id) : null;
  const state = liveState || (channel?.oauth_usage ? { status: 'ready', data: channel.oauth_usage } : null);
  const isZAI = channel?.auth_type === 'zai_oauth';
  const refresh = {
    action: 'refresh-oauth-usage',
    channelID: channel.id,
    disabled: state?.checkin_status === 'loading' || state?.reset_status === 'loading'
  };
  const checkinHtml = buildOAuthUsageCheckinHtml(channel, state || {});
  const anthropicCreditsHtml = channel?.auth_type === 'anthropic_oauth'
    ? buildAnthropicResetCreditsHtml(channel.id) : '';
  if (!state) {
    const placeholder = isZAI
      ? buildQuotaRefreshTrigger(refresh, escapeChannelRefreshText(window.t('channels.zai.plansNotQueried')))
      : buildQuotaRefreshPlaceholder(refresh);
    return `<div class="ch-oauth-usage">${placeholder}${anthropicCreditsHtml}${checkinHtml}</div>`;
  }
  if (state.status === 'loading') {
    return `<div class="ch-oauth-usage">${buildQuotaLoadingHtml(window.t('channels.oauth.usageRefreshing'))}${anthropicCreditsHtml}${checkinHtml}</div>`;
  }
  if (state.status === 'error') {
    const fallback = window.t('channels.oauth.usageFailed');
    const message = formatOAuthUsageError(state.error) || fallback;
    return `<div class="ch-oauth-usage">${buildQuotaRefreshErrorHtml(refresh, message)}${anthropicCreditsHtml}${checkinHtml}</div>`;
  }

  const windows = Array.isArray(state.data?.windows) ? state.data.windows : [];
  const isXAI = channel?.auth_type === 'xai_oauth' || state.data?.provider === 'xai';
  const isCodex = channel?.auth_type === 'codex_oauth';
  const isCursor = channel?.auth_type === 'cursor_oauth' || state.data?.provider === 'cursor';
  const isQoder = channel?.auth_type === 'qoder_oauth' || state.data?.provider === 'qoder';
  const isAccio = channel?.auth_type === 'accio_oauth' || state.data?.provider === 'accio';
  const isCodeBuddy = channel?.auth_type === 'codebuddy_oauth' || state.data?.provider === 'codebuddy';
  const displayedWindows = isCursor
    ? orderCursorUsageWindows(windows)
    : isCodex
      ? orderCodexUsageWindows(windows)
      : windows;
  const rows = isXAI ? buildXAIUsageRows(state.data, refresh) : (isCodeBuddy || isQoder || isAccio) ? [] : displayedWindows.map((windowInfo, windowIndex) => {
    const remaining = Math.min(100, Math.max(0, Number(windowInfo?.remaining_percent) || 0));
    const percent = formatOAuthUsagePercent(remaining);
    const duration = isCursor ? '' : formatOAuthUsageWindowDuration(windowInfo?.limit_window_seconds);
    const limitName = formatOAuthUsageLimitName(windowInfo?.limit_name);
    // 名称与时长的连接方式交给语言包：中文直接相连，英文才需要空格。
    const label = limitName
      ? window.t('channels.oauth.usageLabel', { name: limitName, duration })
      : duration;
    const resetAt = formatOAuthUsageResetAt(windowInfo?.reset_at);
    const accumulatedCost = formatOAuthAccumulatedCost(windowInfo?.standard_cost_microusd);
    const estimatedTotalCost = formatOAuthEstimatedTotalCost(windowInfo?.standard_cost_microusd, remaining);
    const compactAmount = accumulatedCost && estimatedTotalCost
      ? window.t('channels.oauth.usageCompactAmount', { used: accumulatedCost, estimated: estimatedTotalCost })
      : accumulatedCost
        ? window.t('channels.oauth.usageCompactUsed', { used: accumulatedCost })
        : '';
    const compactRemaining = window.t('channels.oauth.usageCompactRemaining', { percent });
    const detailAmount = accumulatedCost && estimatedTotalCost
      ? window.t('channels.oauth.usageDetailAmount', { used: accumulatedCost, estimated: estimatedTotalCost })
      : accumulatedCost
        ? window.t('channels.oauth.usageDetailUsed', { used: accumulatedCost })
        : '';
    const detailLines = [
      label,
      detailAmount,
      window.t('channels.oauth.usageDetailRemaining', { percent }),
      resetAt ? window.t('channels.oauth.usageReset', { time: resetAt }) : ''
    ].filter(Boolean);
    return buildOAuthUsageWindowHtml({
      refresh,
      tooltipID: oauthUsageTooltipID('ch-oauth-usage-tooltip', channel.id, windowIndex),
      label,
      amount: compactAmount,
      value: compactRemaining,
      time: resetAt,
      detailLines,
      ariaLabel: window.t('channels.oauth.usageRemaining', { label, percent }),
      percent: remaining
    });
  });
  if (isQoder) rows.push(...buildQoderUsageRows(state.data?.qoder_credits, refresh));
  if (isAccio) {
    const subscription = state.data?.accio_usage?.subscription;
    if (Number.isFinite(subscription?.remaining_quota)) {
      const remain = subscription.remaining_quota;
      const total = subscription.total_quota;
      rows.push(buildOAuthCreditsHtml({
        remain,
        total,
        used: Number.isFinite(total) ? Math.max(0, total - remain) : undefined
      }, refresh, {
        tooltipID: oauthUsageTooltipID('ch-accio-credits-tooltip', channel.id, 0),
        label: `Accio · ${subscription.unit || window.t('channels.accio.credits')}`
      }));
    }
  }
  const codeBuddyCreditsHtml = isCodeBuddy ? buildCodeBuddyCreditsHtml(state.data?.codebuddy_credits, refresh) : '';
  if (channel?.auth_type === 'loomy_session') {
    const credits = state.data?.loomy_credits;
    const today = loomyBusinessDay();
    const currentCycle = credits?.dailyCycleDate === today;
    for (const [key, labelKey] of [['dailyBalance', 'channels.loomy.daily'], ['balance', 'channels.loomy.permanent']]) {
      const permanent = key === 'balance';
      const remain = credits?.[key];
      // 永久积分仅在有余额时展示满格轨道，不据此编造已用或总额。
      if (permanent && !(Number.isFinite(remain) && remain > 0)) continue;
      rows.push(buildOAuthCreditsHtml({
        remain,
        total: key === 'dailyBalance' && currentCycle ? credits?.dailyQuota : undefined,
        used: key === 'dailyBalance' && currentCycle ? credits?.dailyConsumed : undefined
      }, refresh, {
        tooltipID: oauthUsageTooltipID('ch-loomy-credits-tooltip', channel.id, key),
        label: window.t(labelKey),
        percent: permanent ? 100 : null
      }));
    }
  }
  if (codeBuddyCreditsHtml) rows.push(codeBuddyCreditsHtml);
  const zaiRows = isZAI ? [buildZAIPlanGroupsHtml(state.data?.zai_plans, refresh, {
    formatOAuthUsageResetAt, formatOAuthUsagePercent, buildOAuthUsageWindowHtml, oauthUsageTooltipID, escapeChannelRefreshText
  })].filter(Boolean) : [];
  // 空套餐须同时确认体验和付费均不存在；查询失败不能当成没有套餐。
  if (isZAI) {
    const plans = state.data?.zai_plans;
    const messageKey = state.data?.display_message === 'zai_login_required'
      ? 'channels.zai.loginRequiredForQuota'
      : !plans ? 'channels.zai.plansNotQueried'
        : !plans.gift_known ? 'channels.zai.giftQueryFailed'
          : !plans.gifts?.length && plans.paid_known && !plans.paid && windows.length === 0
            ? 'channels.zai.noPlansReturned' : '';
    if (messageKey) zaiRows.push(buildQuotaRefreshTrigger(refresh, escapeChannelRefreshText(window.t(messageKey))));
  }
  // 每条额度行都是刷新入口；一条都没有时由占位符承担。
  if (rows.length === 0 && zaiRows.length === 0) {
    // 未知套餐沿用横杆，不把占位符伪装成已确认的付费套餐。
    (isZAI ? zaiRows : rows).push(buildQuotaRefreshPlaceholder(refresh));
  }
  const notice = isCursor
    ? formatCursorUsageNotice(state.data?.display_message)
    : state.data?.display_message === 'zai_login_required' ? '' : String(state.data?.display_message || '').trim();
  const warnings = Array.isArray(state.data?.warnings)
    ? state.data.warnings.filter(Boolean).map(warning => `<li>${escapeChannelRefreshText(warning)}</li>`).join('')
    : '';
  // 体验套餐不随付费窗口折叠，未生效状态和时间必须直接可见。
  const windowRows = buildOAuthUsageRowsHtml(channel.id, rows);
  const paidName = state.data?.zai_plans?.paid_name || window.t('channels.zai.paidPlan');
  return `<div class="ch-oauth-usage">
    ${isZAI && rows.length ? `<section class="ch-oauth-usage__plan" aria-label="${escapeChannelRefreshText(paidName)}">
      <div class="ch-oauth-usage__plan-name" title="${escapeChannelRefreshText(paidName)}">${escapeChannelRefreshText(paidName)}</div>${windowRows}</section>` : windowRows}
    ${zaiRows.join('')}
    ${anthropicCreditsHtml}
    ${isCodex ? (buildCodexResetCreditsHtml(state.data, state, channel.id) || buildCodexPurchasedCreditsHtml(state.data)) : ''}
    ${channel?.auth_type === 'antigravity_oauth' ? buildAntigravityCreditsHtml(state.data?.credits) : ''}
    ${notice ? `<div class="ch-oauth-usage__notice" role="status">${escapeChannelRefreshText(notice)}</div>` : ''}
    ${warnings ? `<div role="status"><span>${escapeChannelRefreshText(window.t('channels.oauth.usageWarnings'))}</span><ul>${warnings}</ul></div>` : ''}
    ${checkinHtml}
  </div>`;
}

const MANAGEMENT_ACCOUNT_CHECKIN_STATUSES = [
  'success', 'already_checked', 'manual_required',
  'unsupported', 'credential_invalid', 'credential_forbidden', 'uncertain', 'skipped_disabled'
];

function formatManagementAmount(value, unit) {
  const amount = Number(value);
  if (!Number.isFinite(amount)) return '';
  const normalizedUnit = String(unit || 'USD').trim().toUpperCase();
  const text = amount.toFixed(2);
  return normalizedUnit === 'USD' ? `$${text}` : `${text} ${normalizedUnit}`;
}

function formatManagementCheckinStatus(status) {
  const value = String(status || '').trim();
  if (!value) return '';
  return MANAGEMENT_ACCOUNT_CHECKIN_STATUSES.includes(value)
    ? window.t(`channels.management.status.${value}`)
    : value;
}

// 只有上游同时给出已用、总额和可用百分比才画进度条,缺失用量只展示剩余额度。
function buildManagementWindowHtml(refresh, index, { label, remaining, used, total, percent, sampledAt }) {
  const hasAmounts = Boolean(used && total);
  const numericPercent = Number(percent);
  const hasUsage = hasAmounts && Number.isFinite(numericPercent);
  const percentText = hasUsage ? formatOAuthUsagePercent(Math.min(100, Math.max(0, numericPercent))) : '';
  const availableText = hasUsage ? window.t('channels.management.available', { percent: percentText }) : '';
  return buildOAuthUsageWindowHtml({
    refresh,
    tooltipID: oauthUsageTooltipID('ch-management-tooltip', refresh.channelID, index),
    label,
    // 只有余额时金额紧跟名称，右侧只留采样时间。
    amount: hasAmounts ? `${used}/${total}` : remaining,
    value: hasAmounts ? (remaining || (hasUsage ? `${percentText}%` : '')) : '',
    time: sampledAt,
    detailLines: [
      label,
      hasAmounts ? window.t('channels.management.usage', { used, total }) : '',
      remaining ? window.t('channels.management.remaining', { amount: remaining }) : '',
      availableText,
      sampledAt ? window.t('channels.management.sampledAt', { time: sampledAt }) : ''
    ],
    ariaLabel: availableText,
    percent: hasUsage ? numericPercent : null
  });
}

function buildManagementBalanceRows(refresh, balance) {
  const unit = balance?.unit;
  const remaining = formatManagementAmount(balance?.remaining, unit);
  const used = formatManagementAmount(balance?.used, unit);
  const total = formatManagementAmount(balance?.total, unit);
  const rows = [];
  if (remaining || (used && total)) {
    rows.push(buildManagementWindowHtml(refresh, 0, {
      label: window.t('channels.management.balance'),
      remaining,
      used,
      total,
      percent: balance?.available_percent,
      sampledAt: formatXAIUsageReset(balance?.sampled_at)
    }));
  }
  const subscriptions = Array.isArray(balance?.subscriptions) ? balance.subscriptions : [];
  subscriptions.forEach((entry, index) => {
    const subUsed = formatManagementAmount(entry?.used_usd, unit);
    const subTotal = formatManagementAmount(entry?.limit_usd, unit);
    if (!subUsed || !subTotal) return;
    const name = String(entry?.name || '').trim();
    const windowName = String(entry?.window || '').trim();
    rows.push(buildManagementWindowHtml(refresh, index + 1, {
      label: [name, windowName].filter(Boolean).join(' · ') || window.t('channels.management.subscription'),
      used: subUsed,
      total: subTotal,
      percent: entry?.available_percent
    }));
  });
  return rows;
}

/**
 * @brief 使用共用摘要展示渠道管理账户的签到与余额状态。
 * @param channel 包含管理账户状态的渠道快照。
 * @return 返回管理状态 HTML；无可展示信息时返回空字符串。
 */
function buildManagementAccountStatusHtml(channel) {
  const account = channel?.management_account;
  const profile = String(account?.profile || '').trim();
  if (channel?.auth_type !== 'api_key' || isOpenCodeChannel(channel) || !profile || account?.credential_configured !== true) return '';
  if (typeof isTokenChannelsReadOnly === 'function' && isTokenChannelsReadOnly()) return '';

  // 额度与签到各自读取独立状态:一个 loading 或失败不会禁用另一个。
  const balanceState = typeof getManagementBalanceState === 'function' ? getManagementBalanceState(channel.id) : null;
  const supportsCheckin = (
    typeof managementSupportsCheckin === 'function' &&
    managementSupportsCheckin(profile)
  );
  const checkinState = supportsCheckin && typeof getManagementCheckinState === 'function' ? getManagementCheckinState(channel.id) : null;

  // 本次签到结果优先;没有进行中的签到时回落到持久化的最近一次结果。
  const liveStatus = checkinState?.status === 'ready' ? String(checkinState.data?.status || '').trim() : '';
  const savedStatus = supportsCheckin ? String(account.last_checkin_status || '').trim() : '';
  const checkinStatus = liveStatus || savedStatus;
  const statusText = formatManagementCheckinStatus(checkinStatus);
  const isCompletedCheckin = checkinStatus === 'success' || checkinStatus === 'already_checked';
  const checkedInAt = isCompletedCheckin
    ? formatXAIUsageReset(liveStatus ? checkinState.data?.checked_in_at : account?.last_checkin_at)
    : '';
  const reward = liveStatus ? Number(checkinState.data?.reward) : NaN;
  const rewardText = Number.isFinite(reward) && reward > 0
    ? window.t('channels.management.reward', { amount: formatManagementAmount(reward, balanceState?.data?.balance?.unit) })
    : '';

  const checkinLoading = checkinState?.status === 'loading';
  const checkinButton = supportsCheckin
    ? buildQuotaActionButton('run-management-checkin', channel.id, 'checkin',
      window.t(checkinLoading ? 'channels.management.checkinRunning' : 'channels.management.checkin'),
      { busy: checkinLoading })
    : '';
  const checkedInHtml = checkedInAt
    ? `<div class="ch-oauth-usage__toolbar"><span class="ch-oauth-usage__reset" role="status">${escapeChannelRefreshText(checkedInAt)}</span></div>`
    : '';

  const refresh = { action: 'refresh-management-balance', channelID: channel.id };
  const balanceError = balanceState?.status === 'error' ? String(balanceState.error || '').trim() : '';
  const checkinError = checkinState?.status === 'error' ? String(checkinState.error || '').trim() : '';
  const balanceData = balanceState?.status === 'ready'
    ? balanceState.data?.balance
    : (balanceState ? null : account?.balance);
  // 余额行文字是刷新入口；刷新中、失败或尚无余额时分别由进度文字、错误、占位符代替。
  const balanceHtml = balanceState?.status === 'loading'
    ? buildQuotaLoadingHtml(window.t('channels.management.refreshingBalance'))
    : balanceError
      ? buildQuotaRefreshErrorHtml(refresh, balanceError)
      : buildOAuthUsageRowsHtml(channel.id, buildManagementBalanceRows(refresh, balanceData)) ||
        buildQuotaRefreshPlaceholder(refresh);

  const checkinSummary = checkinStatus === 'already_checked'
    || checkinStatus === 'skipped_disabled'
    ? ''
    : [statusText, rewardText].filter(Boolean).join(' · ');

  return `<div class="ch-oauth-usage">
    ${balanceHtml}
    ${buildCheckinSummaryHtml(checkinSummary)}
    ${checkinError ? `<div class="ch-oauth-usage__error" role="status" title="${escapeChannelRefreshText(checkinError)}">${escapeChannelRefreshText(checkinError)}</div>` : ''}
    ${checkedInHtml}
    ${checkinButton}
  </div>`;
}

const COOLDOWN_CLOCK_ICON = '<svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true" focusable="false"><circle cx="12" cy="12" r="10"/><polyline points="12 6 12 12 16 14"/></svg>';

// 冷却状态以轻量徽标排在健康度列顶部。
function buildChannelCooldownStatusHtml(channel) {
  const statuses = [];
  const channelCooldownMS = Number(channel.cooldown_remaining_ms || 0);
  if (channelCooldownMS > 0) {
    const label = escapeChannelRefreshText(window.t('channels.status.channelCooldownLabel'));
    const timeText = escapeChannelRefreshText(formatCooldownRecoveryTime(channelCooldownMS, 'channels.status.daysHoursUntilRecovery'));
    statuses.push(`<div class="ch-runtime-status ch-runtime-status--channel"><span>${label}</span><span class="ch-runtime-status__clock">${COOLDOWN_CLOCK_ICON}</span><span>${timeText}</span></div>`);
  }

  const coolingKeys = (Array.isArray(channel.key_cooldowns) ? channel.key_cooldowns : [])
    .map(key => Number(key?.cooldown_remaining_ms || 0))
    .filter(remainingMS => remainingMS > 0);
  if (coolingKeys.length > 0) {
    const nextRecoveryMS = Math.min(...coolingKeys);
    const text = escapeChannelRefreshText(window.t('channels.status.keyCooldowns', { count: coolingKeys.length }));
    const timeText = escapeChannelRefreshText(formatCooldownRecoveryTime(nextRecoveryMS, 'channels.status.daysHoursUntilRecovery'));
    const label = window.t('channels.status.viewKeyCooldowns', { count: coolingKeys.length });
    statuses.push(`<button type="button" class="ch-runtime-status ch-runtime-status--keys channel-action-btn" data-action="edit-cooling-keys" data-channel-id="${channel.id}" aria-label="${escapeChannelRefreshText(label)}"><span>${text}</span><span class="ch-runtime-status__clock">${COOLDOWN_CLOCK_ICON}</span><span>${timeText}</span></button>`);
  }

  // 渠道级冷却已覆盖全部模型，模型冷却不再重复展示。
  const coolingModels = channelCooldownMS > 0 ? [] : (Array.isArray(channel.model_cooldowns) ? channel.model_cooldowns : [])
    .map(model => Number(model?.cooldown_remaining_ms || 0))
    .filter(remainingMS => remainingMS > 0);
  if (coolingModels.length > 0) {
    const nextRecoveryMS = Math.min(...coolingModels);
    const text = escapeChannelRefreshText(window.t('channels.status.modelCooldowns', { count: coolingModels.length }));
    const timeText = escapeChannelRefreshText(formatCooldownRecoveryTime(nextRecoveryMS, 'channels.status.daysHoursUntilRecovery'));
    statuses.push(`<div class="ch-runtime-status ch-runtime-status--models"><span>${text}</span><span class="ch-runtime-status__clock">${COOLDOWN_CLOCK_ICON}</span><span>${timeText}</span></div>`);
  }

  return statuses.length > 0
    ? `<div class="ch-cooldown-line">${statuses.join('')}</div>`
    : '';
}

function buildChannelProtocolProbeHtml(channel) {
  const count = Number(channel.protocol_probe_retry_count || 0);
  const remainingMS = Number(channel.protocol_probe_retry_remaining_ms || 0);
  if (count <= 0 || remainingMS <= 0) return '';
  const text = window.t('channels.status.protocolProbeRetries', {
    count,
    time: formatProtocolProbeRetryTime(remainingMS)
  });
  return `<div class="ch-runtime-status ch-runtime-status--protocols">${escapeChannelRefreshText(text)}</div>`;
}

// 健康度列：冷却、调用指标、协议重探与最近一次失败。
function buildChannelHealthHtml(channel, stats) {
  return [
    buildChannelCooldownStatusHtml(channel),
    buildChannelMetricsHtml(stats),
    buildChannelProtocolProbeHtml(channel),
    buildChannelLastRequestHtml(stats)
  ].join('');
}

/**
 * 使用模板引擎创建渠道表格行
 * @param {Object} channel - 渠道数据
 * @returns {HTMLElement|null} 行元素
 */
/**
 * @brief 按公共渠道能力生成卡片与可执行的管理操作。
 * @param channel 用于构建卡片的渠道快照。
 * @return 返回渠道卡片 DOM 节点。
 * @note 复制入口交给各认证类型的复制保存流程处理。
 */
function createChannelCard(channel) {
  const isCooldown = channel.cooldown_remaining_ms > 0;
  const stats = channelStatsById[channel.id] || null;
  const batchRefreshResult = getBatchRefreshResult(channel.id);

  const quotaHtml = buildOAuthUsageStatusHtml(channel) + buildManagementAccountStatusHtml(channel);
  const healthHtml = buildChannelHealthHtml(channel, stats);
  const modelsHtml = buildChannelModelListHtml(channel.id, channel.model_preview ?? channel.models, channel.model_count);

  // 行class
  const rowClasses = ['channel-table-row'];
  if (isCooldown) rowClasses.push('channel-card-cooldown');
  if (!channel.enabled) rowClasses.push('channel-card-disabled');
  if (batchRefreshResult && batchRefreshResult.status) {
    rowClasses.push(`channel-row-refresh-${batchRefreshResult.status}`);
  }

  // 准备模板数据
  const configuredURLs = (Array.isArray(channel.urls) ? channel.urls : [])
    .map(entry => {
      const url = String(entry?.url || '').trim();
      return url && entry?.exact ? `${url}#` : url;
    })
    .filter(Boolean);

  const avatarType = channelAvatarType(channel);
  const cardData = {
    rowClasses: rowClasses.join(' '),
    id: channel.id,
		name: channel.name,
    avatarType,
    avatarHtml: window.channelAvatarContentHTML(avatarType, channel.name),
		nameMultiplierBadge: buildCornerMultiplierBadge(channel.cost_multiplier_min, channel.cost_multiplier_max),
    oauthPlanBadge: buildOAuthPlanBadge(channel),
    url: configuredURLs.join('\n'),
    reachabilityHtml: buildChannelReachabilityHtml(channel),
    batchRefreshStatusHtml: buildBatchRefreshStatusHtml(batchRefreshResult),
    modelsHtml,
    effectivePriorityHtml: buildEffectivePriorityHtml(channel),
    weightHtml: buildChannelWeightHtml(channel),
    quotaHtml: quotaHtml || CHANNEL_EMPTY_CELL_HTML,
    healthHtml: healthHtml || CHANNEL_EMPTY_CELL_HTML,
    enabled: channel.enabled,
    toggleTitle: channel.enabled ? window.t('channels.toggleDisable') : window.t('channels.toggleEnable'),
    toggleSwitchClass: channel.enabled ? 'channel-enable-switch--on' : 'channel-enable-switch--off',
    quotaCellClass: quotaHtml ? '' : 'ch-mobile-empty',
    healthCellClass: healthHtml ? '' : 'ch-mobile-empty',
    mobileLabelQuota: window.t('channels.table.quota'),
    mobileLabelHealth: window.t('channels.table.health'),
    mobileLabelPriority: window.t('channels.table.priority'),
    mobileLabelWeight: window.t('channels.weight'),
    mobileLabelActions: window.t('channels.table.actions')
  };

  return TemplateEngine.render('tpl-channel-card', cardData);
}

/**
 * @brief 为接口地址显示最近一次检测，并保留各 URL 的失败原因。
 * @param channel 当前渠道快照。
 * @return 紧凑状态行的安全 HTML；关闭检测时为空。
 */
function buildChannelReachabilityHtml(channel) {
  if (!channel.reachability_enabled || channel.auth_type !== 'api_key') return '';

  const urls = channel.reachability?.urls || [];
  const reachable = urls.filter(entry => entry.status === 'reachable');
  const now = Date.now();
  const isLongTerm = entry => now - Date.parse(entry.unavailable_since) >= 3 * 86400000;
  const t = (key, values) => window.t(`channels.reachability.${key}`, values);
  let status = 'pending';
  if (urls.length > 0) {
    if (reachable.length === urls.length) status = 'reachable';
    else if (reachable.length > 0) status = 'partial';
    else if (urls.every(entry => entry.status === 'unavailable')) status = 'unavailable';
    else status = 'service_error';
  }

  const summary = [t(status, { count: reachable.length, total: urls.length })];
  if (status === 'reachable') summary.push(t('latency', { ms: Math.max(...reachable.map(entry => entry.latency_ms)) }));
  if (status === 'unavailable' || status === 'service_error') {
    const count = Math.min(...urls.map(entry => entry.consecutive_failures));
    summary.push(t('failures', { count }));
  }
  if (urls.length > 0) summary.push(formatChannelRelativeTime(Math.max(...urls.map(entry => Date.parse(entry.checked_at))), now));
  if (urls.some(isLongTerm)) summary.push(t('longTerm'));

  const details = urls.map(entry => [
    entry.url,
    t(entry.status),
    t('latency', { ms: entry.latency_ms }),
    formatChannelRelativeTime(Date.parse(entry.checked_at), now),
    entry.consecutive_failures > 0 ? t('failures', { count: entry.consecutive_failures }) : '',
    isLongTerm(entry) ? t('longTerm') : '',
    entry.error
  ].filter(Boolean).join(' · '));
  const readonly = isTokenChannelsReadOnly();
  if (!readonly) details.push(t('checkNow'));
  const title = escapeChannelRefreshText(details.join('\n'));
  const className = `ch-reachability ch-reachability--${status}`;
  const busy = checkingChannelReachability.has(channel.id);
  const statusText = busy ? t('checking') : summary.filter(Boolean).join(' · ');
  const label = escapeChannelRefreshText(statusText);
  if (readonly) return `<span class="${className}" title="${title}">${label}</span>`;
  const actionLabel = escapeChannelRefreshText(t('checkStatus', { status: statusText }));
  return `<button type="button" class="${className} channel-action-btn" data-action="check-channel-reachability" data-channel-id="${channel.id}" title="${title}" aria-label="${actionLabel}"${busy ? ' disabled aria-busy="true"' : ''}>${label}</button>`;
}

/**
 * @brief 当前正在通过渠道状态行手动检测的渠道 ID。
 */
const checkingChannelReachability = new Set();

/**
 * @brief 手动检测已配置的接口并更新列表中的状态行。
 * @param channelId 要检测的渠道 ID。
 * @return 检测结束后 resolve，接口失败时保留上次状态并显示错误。
 * @note 同一渠道的检测请求结束前禁用按钮。
 */
async function checkChannelReachability(channelId) {
  const channel = channels.find(entry => entry.id === channelId);
  if (!channel?.reachability_enabled || checkingChannelReachability.has(channelId)) return;

  const updateStatus = () => {
    const current = channels.find(entry => entry.id === channelId);
    const slot = document.querySelector(`[data-reachability-channel-id="${channelId}"]`);
    if (slot && current) slot.innerHTML = buildChannelReachabilityHtml(current);
  };
  checkingChannelReachability.add(channelId);
  updateStatus();
  try {
    const response = await fetchAPIWithAuth(`/admin/channels/${channelId}/reachability`, { method: 'POST' });
    if (!response.success) throw new Error(response.error || window.t('channels.reachability.checkFailed'));
    channel.reachability = response.data;
  } catch (error) {
    window.showError(error.message);
  } finally {
    checkingChannelReachability.delete(channelId);
    updateStatus();
  }
}

async function editChannelCoolingKeys(channelId) {
  await editChannel(channelId);
  if (editingChannelId !== channelId) return;

  const filter = document.getElementById('keyStatusFilter');
  if (filter) filter.value = 'cooldown';
  filterKeysByStatus('cooldown');
}

// 额度文字一点即刷新，先确认避免误触。
function confirmQuotaRefresh(refresh, failedKey) {
  return window.showConfirm({ message: window.t('channels.quotaRefreshConfirm') }).then(confirmed => {
    if (confirmed) return refresh();
  }).catch(error => {
    if (window.showError) window.showError(error?.message || window.t(failedKey));
  });
}

/**
 * 初始化渠道卡片事件委托 (替代inline onclick)
 */
/**
 * @brief 集中绑定渠道列表的管理操作与只读权限拦截。
 * @note 注册列表事件；Loomy 签到成功但任务未完成或存在告警时显示警告级提示。
 */
function initChannelEventDelegation() {
  const container = document.getElementById('channels-container');
  if (!container || container.dataset.delegated) return;

  container.dataset.delegated = 'true';

  // 事件委托：处理渠道多选复选框
  container.addEventListener('change', (e) => {
    const headerCheckbox = e.target.closest('#visibleSelectionCheckbox');
    if (headerCheckbox) {
      toggleVisibleChannelsSelection();
      return;
    }

    const checkbox = e.target.closest('.channel-select-checkbox');

    if (!checkbox) return;

    const channelId = normalizeSelectedChannelID(checkbox.dataset.channelId);
    if (!channelId) return;

    if (checkbox.checked) {
      selectedChannelIds.add(channelId);
    } else {
      selectedChannelIds.delete(channelId);
    }

    if (typeof updateBatchChannelSelectionUI === 'function') {
      updateBatchChannelSelectionUI();
    }
  });

  container.addEventListener('input', (e) => {
    const input = e.target.closest('.ch-priority-input');
    if (!input || isTokenChannelsReadOnly()) return;
    // 只标记脏状态：保存会重渲染列表，输入中途自动保存会夺走焦点并吞掉后续按键
    input.classList.add('is-dirty');
  });

  container.addEventListener('keydown', (e) => {
    const sortHeader = e.target.closest('th[data-sort-key]');
    if (sortHeader && (e.key === 'Enter' || e.key === ' ')) {
      e.preventDefault();
      toggleChannelsSort(sortHeader.dataset.sortKey);
      return;
    }
    const input = e.target.closest('.ch-priority-input');
    if (!input || isTokenChannelsReadOnly()) return;
    if (e.key === 'Enter') {
      e.preventDefault();
      saveInlineChannelValue(input);
    } else if (e.key === 'Escape') {
      resetInlineChannelInput(input);
    }
  });

  container.addEventListener('focusout', (e) => {
    const input = e.target.closest('.ch-priority-input');
    if (!input || isTokenChannelsReadOnly()) return;
    saveInlineChannelValue(input);
  });

  // 事件委托：处理所有渠道操作按钮
  container.addEventListener('click', (e) => {
    const sortHeader = e.target.closest('th[data-sort-key]');
    if (sortHeader) {
      toggleChannelsSort(sortHeader.dataset.sortKey);
      return;
    }

    const modelToggle = e.target.closest('.ch-model-toggle');
    if (modelToggle) {
      toggleChannelModelPopover(modelToggle);
      return;
    }

    const modelChip = e.target.closest('.ch-model-chip');
    if (modelChip) {
      copyChannelModelName(modelChip.dataset.model);
      return;
    }

    const lastRequestCopyBtn = e.target.closest('.ch-last-request__copy');
    if (lastRequestCopyBtn) {
      copyChannelLastRequestFailure(lastRequestCopyBtn);
      return;
    }

    const refreshResultBtn = e.target.closest('.channel-refresh-result-action');
    if (refreshResultBtn) {
      const channelId = parseInt(refreshResultBtn.dataset.channelId, 10);
      switch (refreshResultBtn.dataset.action) {
        case 'clear-batch-refresh-result':
          clearBatchRefreshResult(channelId);
          break;
      }
      return;
    }

    const btn = e.target.closest('.channel-action-btn');
    if (!btn) return;

    const action = btn.dataset.action;
    if (isTokenChannelsReadOnly() && ['edit', 'edit-cooling-keys', 'refresh-oauth-usage', 'reset-anthropic-quota', 'checkin-codebuddy', 'checkin-loomy', 'checkin-qoder', 'install-qoder-umid', 'reset-codex-quota', 'refresh-management-balance', 'run-management-checkin', 'check-channel-reachability', 'test', 'copy', 'delete', 'toggle'].includes(action)) {
      return;
    }
    const channelId = parseInt(btn.dataset.channelId);
    const channelName = btn.dataset.channelName;
    const enabled = btn.dataset.enabled === 'true';

    switch (action) {
      case 'edit':
        editChannel(channelId);
        break;
      case 'toggle-oauth-usage-windows':
        toggleOAuthUsageWindows(btn);
        break;
      case 'edit-cooling-keys':
        editChannelCoolingKeys(channelId);
        break;
      case 'check-channel-reachability':
        void checkChannelReachability(channelId);
        break;
      case 'refresh-oauth-usage':
        if (typeof refreshOAuthUsage === 'function') {
          confirmQuotaRefresh(() => refreshOAuthUsage(channelId), 'channels.oauth.usageFailed');
        }
        break;
      case 'reset-anthropic-quota':
        if (typeof confirmAnthropicQuotaReset === 'function') {
          confirmAnthropicQuotaReset(channelId).catch(() => {});
        }
        break;
      case 'checkin-qoder':
        checkInQoder(channelId).then(result => {
          if (['claimed', 'already_claimed'].includes(result?.status)) window.showSuccess?.(formatChannelProviderCheckin('qoder', result));
        }).catch(error => { if (window.showError) window.showError(error?.message || window.t('channels.qoder.checkinFailed')); });
        break;
      case 'install-qoder-umid':
        installQoderUMID().catch(error => { if (window.showError) window.showError(error?.message || window.t('channels.qoder.componentFailed')); });
        break;
      case 'checkin-codebuddy':
        checkInCodeBuddy(channelId).then(result => {
          const view = typeof module !== 'undefined' && module.exports ? require('./provider-checkin.js') : window.ProviderCheckin;
          const message = view.formatProviderCheckin('codebuddy', result, window.t);
          if (view.codeBuddyCheckinCompleted(result.status)) window.showSuccess?.(message);
          else if (result.status === 'failed') window.showError?.(message);
          else window.showWarning?.(message);
        }).catch(error => window.showError?.(error?.response?.error || window.t('channels.codebuddy.checkinFailed')));
        break;
      case 'checkin-loomy':
        if (typeof checkInLoomy === 'function') {
          checkInLoomy(channelId).then(result => {
            const message = loomyCheckinMessage(result);
            if (result.onboarding === 'pending' || result.warnings?.length) window.showNotification?.(message, 'warning');
            else window.showSuccess?.(message);
          }).catch(error => window.showError?.(error.message));
        }
        break;
      case 'refresh-management-balance':
        if (typeof refreshManagementBalance === 'function') {
          confirmQuotaRefresh(() => refreshManagementBalance(channelId), 'channels.management.balanceFailed');
        }
        break;
      case 'run-management-checkin':
        if (typeof runManagementCheckin === 'function') {
          runManagementCheckin(channelId).catch(error => {
            if (window.showError) window.showError(error?.message || window.t('channels.management.checkinFailed'));
          });
        }
        break;
      case 'reset-codex-quota':
        if (typeof resetCodexQuota === 'function') {
          const count = Math.max(0, Number(btn.dataset.resetCount) || 0);
          const expiry = btn.dataset.resetExpiry || window.t('channels.oauth.resetCreditExpiresUnknown');
          window.showConfirm({
            message: window.t('channels.oauth.resetConfirm', { count, time: expiry }),
            danger: true
          }).then(confirmed => {
            if (!confirmed) return;
            return resetCodexQuota(channelId).then(result => {
              const hasWarnings = Array.isArray(result?.warnings) && result.warnings.length > 0;
              const message = !result?.usage || hasWarnings
                ? window.t('channels.oauth.resetSuccessNeedsRefresh')
                : window.t('channels.oauth.resetSuccess');
              window.showSuccess(message);
            });
          }).catch(error => {
            window.showError(error?.message || window.t('channels.oauth.resetFailed'));
          });
        }
        break;
      case 'test':
        testChannel(channels.find(channel => channel.id === channelId));
        break;
      case 'toggle':
        toggleChannel(channelId, !enabled);
        break;
      case 'copy':
        copyChannel(channelId, channelName);
        break;
      case 'delete':
        deleteChannel(channelId, channelName);
        break;
    }
  });

  // 点击失败详情、模型弹层外部或按 Esc 时自动关闭（仅注册一次）
  if (!document._chLastRequestDetailListener) {
    document._chLastRequestDetailListener = true;
    document.addEventListener('click', (e) => {
      if (!e.target.closest('.ch-model-picker')) closeChannelModelPopovers();
      if (e.target.closest('.ch-last-request__detail')) return;
      document.querySelectorAll('.ch-last-request__detail[open]').forEach((d) => {
        d.removeAttribute('open');
      });
    }, true);
    document.addEventListener('keydown', (e) => {
      if (e.key === 'Escape') closeChannelModelPopovers();
    });
  }
}

function buildChannelSortHeader(key, className, label) {
  const active = channelsSort.key === key;
  const ariaSort = active ? (channelsSort.order === 'asc' ? 'ascending' : 'descending') : 'none';
  return `<th class="${className} sortable${active ? ' sorted' : ''}" data-sort-key="${key}"${active ? ` data-sort-order="${channelsSort.order}"` : ''} aria-sort="${ariaSort}" tabindex="0">${label}<span class="sort-indicator" aria-hidden="true"></span></th>`;
}

/**
 * @brief 渲染渠道列表，并为可见 ZAI 套餐安排到点显示更新。
 * @param channelsToRender 当前显示的渠道，缺省为全部渠道。
 */
function renderChannels(channelsToRender = channels) {
  scheduleZAIUsageDisplayUpdate(channelsToRender || [], {
    getState: id => typeof getOAuthUsageState === 'function' ? getOAuthUsageState(id) : null,
    renderCell: channel => buildOAuthUsageStatusHtml(channel) + buildManagementAccountStatusHtml(channel)
  });
  const el = document.getElementById('channels-container');
  if ((!channelsToRender || channelsToRender.length === 0) && typeof channelsLoadFailed !== 'undefined' && channelsLoadFailed) {
    el.innerHTML = `<div class="glass-card channels-load-error" role="alert">
      <p>${window.t('channels.loadChannelsFailed')}</p>
      <button type="button" class="btn btn-secondary btn-sm" data-action="retry-load-channels">${window.t('common.retry')}</button>
    </div>`;
    if (typeof updateBatchChannelSelectionUI === 'function') {
      updateBatchChannelSelectionUI();
    }
    return;
  }
  if (!channelsToRender || channelsToRender.length === 0) {
    el.innerHTML = `<div class="glass-card">${window.t('channels.noChannels')}</div>`;
    if (typeof updateBatchChannelSelectionUI === 'function') {
      updateBatchChannelSelectionUI();
    }
    return;
  }

  // 初始化事件委托（仅一次）
  initChannelEventDelegation();

  // 构建表格
  const thead = `<thead>
    <tr>
      <th class="ch-col-checkbox"><label id="visibleSelectionToggle" class="channel-selection-toggle channel-table-selection-toggle" data-i18n-title="channels.batchSelectVisible" title="全选"><input id="visibleSelectionCheckbox" type="checkbox" data-change-action="toggle-visible-channels-selection"><span id="visibleSelectionToggleText" data-i18n="channels.batchSelectVisible">全选</span></label></th>
      ${buildChannelSortHeader('name', 'ch-col-name', window.t('channels.table.nameAndUrl'))}
      <th class="ch-col-health">${window.t('channels.table.health')}</th>
      <th class="ch-col-quota">${window.t('channels.table.quota')}</th>
      ${buildChannelSortHeader('priority', 'ch-col-priority', window.t('channels.table.priority'))}
      <th class="ch-col-weight">${window.t('channels.weight')}</th>
      ${buildChannelSortHeader('enabled', 'ch-col-actions', window.t('channels.table.enabledAndActions'))}
    </tr>
  </thead>`;

  const tbody = document.createElement('tbody');
  channelsToRender.forEach(channel => {
    const row = createChannelCard(channel);
    if (row) tbody.appendChild(row);
  });

  el.innerHTML = `<div class="table-container channel-table-container"><table class="modern-table channel-table">${thead}</table></div>`;
  el.querySelector('table').appendChild(tbody);
  if (window.i18n && window.i18n.translatePage) {
    window.i18n.translatePage(el);
  }
  observeChannelModelLists(el);

  // 模板渲染后设置 checkbox 选中态
  el.querySelectorAll('.channel-select-checkbox').forEach(cb => {
    cb.checked = selectedChannelIds.has(normalizeSelectedChannelID(cb.dataset.channelId));
  });


  if (typeof updateBatchChannelSelectionUI === 'function') {
    updateBatchChannelSelectionUI();
  }
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = {
    isCredentialChannelAuthType,
    buildChannelModelListHtml,
    buildChannelModelPopoverHtml,
    mountChannelModelPopover,
    copyChannelModelName,
    buildChannelMetricsHtml,
    buildChannelHealthHtml,
    buildChannelReachabilityHtml,
    buildOAuthUsageStatusHtml,
    toggleOAuthUsageWindows,
    buildManagementAccountStatusHtml,
    initChannelEventDelegation,
    formatCooldownRecoveryTime,
    isOpenCodeGoChannel,
    isOpenCodeChannel,
    channelAvatarType,
    channelShowsOAuthUsage,
    supportsManualCodeBuddyCheckin,
    saveInlineChannelValue
  };
}
