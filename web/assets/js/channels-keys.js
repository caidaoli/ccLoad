// 统一Key解析函数（DRY原则）
function parseKeys(input) {
  if (!input || !input.trim()) return [];

  const keys = input
    .split(/[,\n]/)
    .map(k => k.trim())
    .filter(k => k);

  return [...new Set(keys)];
}

/**
 * @brief 统一判断当前渠道 Key 编辑区是否受凭证模式约束。
 * @return 凭证渠道返回 true；编辑认证类型尚未定义或普通 Key 渠道返回 false。
 */
function isChannelKeyEditorReadOnly() {
  return typeof editingChannelAuthType !== 'undefined' &&
    isCredentialChannelAuthType(editingChannelAuthType);
}

function canFetchInlineKeyRate() {
  if (isChannelKeyEditorReadOnly() || typeof window === 'undefined' ||
    typeof window.getManagementAccountRateConfig !== 'function') {
    return false;
  }
  const config = window.getManagementAccountRateConfig();
  return Boolean(config && ['new_api', 'sub2api', 'sub2api_pro'].includes(config.profile));
}

function normalizeKeyAllowedModels(models) {
  const seen = new Set();
  const normalized = [];
  for (const value of Array.isArray(models) ? models : []) {
    const modelName = String(value || '').trim();
    const key = modelName.toLowerCase();
    if (!modelName || seen.has(key)) continue;
    seen.add(key);
    normalized.push(modelName);
  }
  return normalized;
}

function routingKeyModelName(value) {
  const modelName = String(value || '').trim();
  const match = modelName.match(/^(.*?)\(([^()]*)\)$/);
  if (!match) return modelName;
  const suffix = match[2].trim().toLowerCase();
  const knownLevel = ['none', 'auto', '-1', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'].includes(suffix);
  if (!knownLevel && !/^\d+$/.test(suffix)) return modelName;
  return match[1].trim() || modelName;
}

function normalizeKeyCostMultiplier(value) {
  const parsed = Number(value);
  if (!Number.isFinite(parsed) || parsed < 0) return 1;
  return parsed;
}

function normalizeInlineKeyRow(row) {
  if (row && typeof row === 'object') {
    const normalized = {
      api_key: String(row.api_key || '').trim(),
      note: String(row.note || '').trim(),
      allowed_models: normalizeKeyAllowedModels(row.allowed_models),
      model_scope_auto: row.model_scope_auto === true,
      cost_multiplier: normalizeKeyCostMultiplier(row.cost_multiplier),
      priority: Number(row.priority ?? 0),
      weight: Number(row.weight ?? 0)
    };
    if (Array.isArray(row.detected_models) && row.detected_models.length > 0) {
      normalized.detected_models = normalizeKeyAllowedModels(row.detected_models);
    }
    if (row.model_scope_empty === true) normalized.model_scope_empty = true;
    return normalized;
  }
  return {
    api_key: String(row || '').trim(),
    note: '',
    allowed_models: [],
    model_scope_auto: false,
    cost_multiplier: 1,
    priority: 0,
    weight: 0
  };
}

function pruneKeyAllowedModels(rows, configuredModels) {
  const configured = new Set(
    (Array.isArray(configuredModels) ? configuredModels : [])
      .map(entry => routingKeyModelName(typeof entry === 'string' ? entry : entry?.model).toLowerCase())
      .filter(Boolean)
  );
  return (Array.isArray(rows) ? rows : []).map(row => {
    const normalized = normalizeInlineKeyRow(row);
    if (normalized.allowed_models.length === 0) return normalized;
    normalized.allowed_models = normalized.allowed_models.filter(model => configured.has(model.toLowerCase()));
    if (normalized.allowed_models.length === 0) normalized.model_scope_empty = true;
    return normalized;
  });
}

function makeInlineKeyRow(apiKey = '', note = '', allowedModels = []) {
  return normalizeInlineKeyRow({ api_key: apiKey, note, allowed_models: allowedModels });
}

function normalizeInlineKeyTableData() {
  inlineKeyTableData = inlineKeyTableData.map(normalizeInlineKeyRow);
}

function syncInlineKeyModelScopesWithConfiguredModels() {
  const nextRows = pruneKeyAllowedModels(inlineKeyTableData, redirectTableData);
  const changed = nextRows.some((row, index) => {
    const current = normalizeInlineKeyRow(inlineKeyTableData[index]);
    return row.allowed_models.length !== current.allowed_models.length ||
      row.allowed_models.some((model, modelIndex) => model !== current.allowed_models[modelIndex]) ||
      Boolean(row.model_scope_empty) !== Boolean(current.model_scope_empty);
  });
  if (!changed) return false;
  inlineKeyTableData = nextRows;
  renderInlineKeyTable();
  return true;
}

function getInlineKeyValue(index) {
  return normalizeInlineKeyRow(inlineKeyTableData[index]).api_key;
}

function getInlineKeyRows() {
  normalizeInlineKeyTableData();
  return inlineKeyTableData;
}

function getInlineKeyValues() {
  return getInlineKeyRows().map(row => row.api_key);
}

function getValidInlineKeyRows() {
  return getInlineKeyRows().filter(row => row.api_key);
}

function selectModelFetchKeyEntries(rows, states, allowCooldownFallback = true, allowScopeEmpty = false) {
  const statesByIndex = new Map(
    (Array.isArray(states) ? states : [])
      .filter(Boolean)
      .map(state => [Number(state.key_index), state])
  );
  const available = [];
  const scopeEmpty = [];
  let fallback = null;
  for (const [index, row] of (Array.isArray(rows) ? rows : []).entries()) {
    const normalizedRow = normalizeInlineKeyRow(row);
    const apiKey = normalizedRow.api_key;
    const state = statesByIndex.get(index);
    const cooldownRemaining = Number(state?.cooldown_remaining_ms || 0);
    const scopeAutoDisabled = Boolean(normalizedRow.model_scope_empty);
    if (!apiKey) continue;
    // 手动禁用的 Key 不参与探测；作用域被裁剪空而自动禁用的 Key 凭据仍有效，
    // 仅当调用方显式允许（allowScopeEmpty）时降级参与只读模型探测。
    if (state?.disabled && (!allowScopeEmpty || !scopeAutoDisabled)) continue;
    if (cooldownRemaining > 0) {
      if (!scopeAutoDisabled && allowCooldownFallback &&
          (!fallback || cooldownRemaining < fallback.cooldownRemaining)) {
        fallback = { keyIndex: index, apiKey, cooldownRemaining };
      }
      continue;
    }
    if (scopeAutoDisabled) {
      if (!allowScopeEmpty) continue;
      scopeEmpty.push({ keyIndex: index, apiKey });
      continue;
    }
    available.push({ keyIndex: index, apiKey });
  }
  if (available.length > 0) {
    return available.concat(scopeEmpty);
  }
  const entries = [];
  if (allowCooldownFallback && fallback) {
    entries.push({ keyIndex: fallback.keyIndex, apiKey: fallback.apiKey });
  }
  return entries.concat(scopeEmpty);
}

function countConfiguredInlineKeys(rows) {
  let count = 0;
  for (const row of Array.isArray(rows) ? rows : []) {
    const apiKey = normalizeInlineKeyRow(row).api_key;
    if (apiKey) count++;
  }
  return count;
}

/**
 * @brief 根据当前有效 Key 同步表单隐藏字段和排序按钮状态。
 */
function syncInlineKeyControls() {
  const validRows = getValidInlineKeyRows();
  const hiddenInput = document.getElementById('channelApiKey');
  if (hiddenInput) {
    hiddenInput.value = validRows.map(row => row.api_key).join(',');
  }
  const sortButton = document.getElementById('sortKeysBtn');
  if (sortButton) sortButton.disabled = isChannelKeyEditorReadOnly() || validRows.length < 2;
}

function setInlineKeyTableDataFromAPI(apiKeys) {
  inlineKeyTableData = (apiKeys || []).map(item => {
    if (item && typeof item === 'object') {
      return normalizeInlineKeyRow({
        api_key: item.api_key || '',
        note: item.note || '',
        allowed_models: item.allowed_models || [],
        detected_models: item.detected_models || [],
        model_scope_empty: item.model_scope_empty === true,
        model_scope_auto: item.model_scope_auto === true,
        cost_multiplier: item.cost_multiplier,
        priority: item.priority,
        weight: item.weight
      });
    }
    return makeInlineKeyRow(item || '', '');
  });
  if (inlineKeyTableData.length === 0) {
    inlineKeyTableData = [makeInlineKeyRow()];
  }
}

let keyModelScopeEditingIndex = -1;
let keyModelScopeTrigger = null;
let keyModelScopeDetectionGeneration = 0;
let keyModelScopeOpenedGeneration = 0;
let keyModelScopeExtraModels = [];
let keyModelScopeDetectedModels = [];
let keyModelScopeAuto = false;
let keyModelScopeAllowedModels = [];

// rewrite 仅探测命中需要；渲染只展示逻辑模型，按重定向目标即可。
function configuredKeyModelScopeOptions(rewrite = null) {
  const options = [];
  const byModel = new Map();
  const rows = typeof redirectTableData !== 'undefined' && Array.isArray(redirectTableData)
    ? redirectTableData
    : [];
  for (const row of rows) {
    const modelName = routingKeyModelName(row?.model);
    const key = modelName.toLowerCase();
    if (!modelName || modelName === '*') continue;
    let option = byModel.get(key);
    if (!option) {
      option = { model: modelName, upstreamModels: [], disabled: true };
      byModel.set(key, option);
      options.push(option);
    }
    for (const upstream of editorFinalUpstreamModels(rows, row, rewrite)) {
      if (!option.upstreamModels.some(name => name.toLowerCase() === upstream.toLowerCase())) {
        option.upstreamModels.push(upstream);
      }
    }
    option.disabled = option.disabled && Boolean(row?.disabled);
  }
  for (const modelName of normalizeKeyAllowedModels(keyModelScopeExtraModels)) {
    const key = modelName.toLowerCase();
    if (modelName === '*' || byModel.has(key)) continue;
    byModel.set(key, { model: modelName, upstreamModels: [modelName], disabled: false });
    options.push(byModel.get(key));
  }
  return options;
}

function setKeyModelScopeStatus(message = '', isError = false) {
  const status = document.getElementById('keyModelScopeStatus');
  if (!status) return;
  status.textContent = message;
  status.classList.toggle('key-model-scope-status--error', Boolean(message && isError));
}

function getKeyModelScopeCheckboxes() {
  return Array.from(document.querySelectorAll('#keyModelScopeList input[name="keyAllowedModel"]'));
}

function getVisibleKeyModelScopeCheckboxes() {
  return getKeyModelScopeCheckboxes().filter(checkbox => !checkbox.closest?.('.key-model-scope-option')?.hidden);
}

function syncKeyModelScopeToggleAll() {
  const toggle = document.getElementById('keyModelScopeToggleAll');
  if (!toggle) return;
  const visible = getVisibleKeyModelScopeCheckboxes();
  const selected = visible.filter(checkbox => checkbox.checked).length;
  const allowAll = document.getElementById('keyModelScopeAll')?.checked !== false;
  toggle.checked = visible.length > 0 && selected === visible.length;
  toggle.indeterminate = selected > 0 && selected < visible.length;
  toggle.disabled = allowAll || visible.length === 0;
}

function updateKeyModelScopeSelectionCount() {
  const count = document.getElementById('keyModelScopeSelectionCount');
  const checkboxes = getKeyModelScopeCheckboxes();
  if (count) {
    const selected = checkboxes.filter(checkbox => checkbox.checked).length;
    count.textContent = window.t('channels.keyModelsSelectionCount', { selected, total: checkboxes.length });
  }
  syncKeyModelScopeToggleAll();
}

function setVisibleKeyModelScopeChecked(checked) {
  const visible = getVisibleKeyModelScopeCheckboxes();
  if (visible.length === 0) return false;
  for (const checkbox of visible) {
    checkbox.checked = Boolean(checked);
  }
  keyModelScopeAuto = false;
  updateKeyModelScopeSelectionCount();
  setKeyModelScopeStatus();
  return true;
}

function syncKeyModelScopeControls() {
  const allowAll = document.getElementById('keyModelScopeAll')?.checked !== false;
  const list = document.getElementById('keyModelScopeList');
  getKeyModelScopeCheckboxes().forEach(checkbox => {
    checkbox.disabled = allowAll;
  });
  list?.setAttribute('aria-disabled', String(allowAll));
  updateKeyModelScopeSelectionCount();
}

function renderKeyModelScopeOptions(allowedModels, selectNone = false) {
  const list = document.getElementById('keyModelScopeList');
  if (!list) return;
  list.replaceChildren();

  const allowed = new Set(normalizeKeyAllowedModels(allowedModels).map(name => name.toLowerCase()));
  const unrestricted = allowed.size === 0;
  for (const option of configuredKeyModelScopeOptions()) {
    const label = document.createElement('label');
    label.className = 'key-model-scope-option';
    label.dataset.searchText = `${option.model} ${option.upstreamModels.join(' ')}`.toLowerCase();

    const checkbox = document.createElement('input');
    checkbox.type = 'checkbox';
    checkbox.name = 'keyAllowedModel';
    checkbox.value = option.model;
    checkbox.checked = !selectNone && (unrestricted || allowed.has(option.model.toLowerCase()));

    const name = document.createElement('span');
    name.className = 'key-model-scope-option__name';
    name.textContent = option.model;
    label.append(checkbox, name);
    if (option.disabled) {
      const state = document.createElement('span');
      state.className = 'key-model-scope-option__state';
      state.textContent = window.t('channels.keyModelDisabled');
      label.append(state);
    }
    list.appendChild(label);
  }
  updateKeyModelScopeSelectionCount();
}

function openKeyModelScopeModal(index, trigger) {
  if (isChannelKeyEditorReadOnly()) return false;
  const modal = document.getElementById('keyModelScopeModal');
  const row = normalizeInlineKeyRow(inlineKeyTableData[index]);
  if (!modal || !row) return false;

  keyModelScopeEditingIndex = index;
  keyModelScopeOpenedGeneration = ++keyModelScopeDetectionGeneration;
  keyModelScopeExtraModels = normalizeKeyAllowedModels(row.allowed_models);
  keyModelScopeDetectedModels = normalizeKeyAllowedModels(row.detected_models);
  keyModelScopeAuto = row.model_scope_auto;
  keyModelScopeAllowedModels = normalizeKeyAllowedModels(row.allowed_models);
  keyModelScopeTrigger = trigger || document.activeElement;
  const scopeWasEmptied = row.model_scope_empty === true;
  renderKeyModelScopeOptions(row.allowed_models, scopeWasEmptied);
  const allowAll = document.getElementById('keyModelScopeAll');
  if (allowAll) allowAll.checked = !scopeWasEmptied && row.allowed_models.length === 0;
  const search = document.getElementById('keyModelScopeSearch');
  if (search) search.value = '';
  const title = document.getElementById('keyModelScopeModalTitle');
  if (title) title.textContent = window.t('channels.keyModelsDialogTitle', { index: index + 1 });
  setKeyModelScopeStatus();
  syncKeyModelScopeControls();
  const detectButton = document.getElementById('detectKeyModelScopeBtn');
  if (detectButton) {
    detectButton.disabled = false;
    detectButton.removeAttribute('aria-busy');
  }

  document.getElementById('channelModal')?.setAttribute('inert', '');
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  allowAll?.focus();
  return true;
}

function closeKeyModelScopeModal(restoreFocus = true) {
  const modal = document.getElementById('keyModelScopeModal');
  if (!modal) return;
  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.getElementById('channelModal')?.removeAttribute('inert');
  if (restoreFocus && keyModelScopeTrigger && typeof keyModelScopeTrigger.focus === 'function') {
    keyModelScopeTrigger.focus();
  }
  keyModelScopeEditingIndex = -1;
  keyModelScopeDetectionGeneration++;
  keyModelScopeExtraModels = [];
  keyModelScopeDetectedModels = [];
  keyModelScopeAuto = false;
  keyModelScopeAllowedModels = [];
  keyModelScopeTrigger = null;
}

function confirmKeyModelScope() {
  if (keyModelScopeEditingIndex < 0) return false;
  const allowAll = document.getElementById('keyModelScopeAll')?.checked !== false;
  const allowedModels = allowAll
    ? []
    : getKeyModelScopeCheckboxes().filter(checkbox => checkbox.checked).map(checkbox => checkbox.value);
  if (!allowAll && allowedModels.length === 0) {
    setKeyModelScopeStatus(window.t('channels.keyModelsSelectAtLeastOne'), true);
    getKeyModelScopeCheckboxes()[0]?.focus();
    return false;
  }

  const index = keyModelScopeEditingIndex;
  const row = normalizeInlineKeyRow(inlineKeyTableData[index]);
  row.allowed_models = normalizeKeyAllowedModels(allowedModels);
  row.model_scope_auto = !allowAll && keyModelScopeAuto &&
    row.allowed_models.length === keyModelScopeAllowedModels.length &&
    row.allowed_models.every(model => keyModelScopeAllowedModels.some(name => name.toLowerCase() === model.toLowerCase()));
  if (keyModelScopeDetectionGeneration > keyModelScopeOpenedGeneration && keyModelScopeDetectedModels.length > 0) {
    row.detected_models = [...keyModelScopeDetectedModels];
  }
  delete row.model_scope_empty;
  inlineKeyTableData[index] = row;
  markChannelFormDirty();
  closeKeyModelScopeModal(false);
  renderInlineKeyTable();
  requestAnimationFrame(() => {
    document.querySelector(`.key-model-scope-btn[data-index="${index}"]`)?.focus();
  });
  return true;
}

function filterKeyModelScopeOptions(query) {
  const normalized = String(query || '').trim().toLowerCase();
  document.querySelectorAll('#keyModelScopeList .key-model-scope-option').forEach(option => {
    option.hidden = Boolean(normalized && !String(option.dataset.searchText || '').includes(normalized));
  });
  updateKeyModelScopeSelectionCount();
}

/**
 * @brief 使用当前渠道配置及未保存的请求改写规则探测单个 Key 的模型范围。
 * @return Promise<void>：匹配结果已更新到范围选择区，或错误已在弹窗反馈。
 * @note 结果仅应用于仍打开的同一 Key 范围会话，确认后才写入渠道草稿。
 */
async function detectKeyModelScope() {
  if (keyModelScopeEditingIndex < 0) return;
  const detectionIndex = keyModelScopeEditingIndex;
  const detectionGeneration = ++keyModelScopeDetectionGeneration;
  const isCurrentDetection = () => keyModelScopeEditingIndex === detectionIndex &&
    keyModelScopeDetectionGeneration === detectionGeneration;
  const row = normalizeInlineKeyRow(inlineKeyTableData[detectionIndex]);
  const urls = getValidInlineURLConfigs();
  if (!row.api_key || urls.length === 0) {
    setKeyModelScopeStatus(window.t('channels.keyModelsDetectNeedsConfig'), true);
    return;
  }
  const rewrite = currentEditorUpstreamModelRewrite();

  const button = document.getElementById('detectKeyModelScopeBtn');
  if (button) {
    button.disabled = true;
    button.setAttribute('aria-busy', 'true');
  }
  setKeyModelScopeStatus(window.t('channels.keyModelsDetecting'));
  try {
    const proxyURL = String(document.getElementById?.('channelProxyURL')?.value || '').trim();
    const response = await fetchAPIWithAuth('/admin/channels/models/fetch', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        urls,
        api_keys: [row.api_key],
        per_key: true,
        custom_request_rules: window.collectCustomRulesForSubmit(),
        ...(proxyURL ? { proxy_url: proxyURL } : {})
      })
    });
    if (!isCurrentDetection()) return;
    if (!response.success) throw new Error(response.error || window.t('channels.fetchModelsFailed', { error: '' }));
    const data = response.data || {};
    const keyResult = Array.isArray(data.key_models) ? data.key_models[0] : null;
    if (keyResult?.error) throw new Error(keyResult.error);
    const fetchedEntries = Array.isArray(keyResult?.models) ? keyResult.models : data.models || [];
    const detectedTargets = normalizeKeyAllowedModels(fetchedEntries
      .flatMap(entry => [entry?.model, entry?.redirect_model])
      .map(routingKeyModelName));
    const fetched = new Set(detectedTargets.map(name => name.toLowerCase()));

    let matched = 0;
    const matchedTargets = [];
    const checks = [];
    const targetsByModel = new Map(configuredKeyModelScopeOptions(rewrite).map(option =>
      [option.model.toLowerCase(), option.upstreamModels]));
    for (const checkbox of getKeyModelScopeCheckboxes()) {
      const logical = checkbox.value.toLowerCase();
      const upstreamModels = targetsByModel.get(logical) || [];
      const hit = upstreamModels.some(name => fetched.has(name.toLowerCase()));
      checks.push({ checkbox, hit });
      if (hit) {
        matched++;
        matchedTargets.push(...upstreamModels.filter(name => fetched.has(name.toLowerCase())));
      }
    }
    if (matched === 0) throw new Error(window.t('channels.keyModelsDetectNoMatch'));
    const storedTargets = normalizeKeyAllowedModels(matchedTargets);
    if (JSON.stringify(storedTargets).length > 8000) {
      throw new Error(window.t('channels.keyModelsDetectTooLong'));
    }
    for (const item of checks) item.checkbox.checked = item.hit;
    keyModelScopeDetectedModels = storedTargets;
    keyModelScopeAllowedModels = checks.filter(item => item.hit).map(item => item.checkbox.value);
    keyModelScopeAuto = true;
    const allowAll = document.getElementById('keyModelScopeAll');
    if (allowAll) allowAll.checked = false;
    syncKeyModelScopeControls();
    setKeyModelScopeStatus(window.t('channels.keyModelsDetected', { count: matched }));
  } catch (error) {
    if (isCurrentDetection()) {
      setKeyModelScopeStatus(window.t('channels.keyModelsDetectFailed', { error: error.message }), true);
    }
  } finally {
    if (button && isCurrentDetection()) {
      button.disabled = false;
      button.removeAttribute('aria-busy');
    }
  }
}

function initKeyModelScopeModalEvents() {
  const modal = document.getElementById('keyModelScopeModal');
  if (!modal || modal.dataset.bound) return;
  modal.querySelectorAll('[data-action="close-key-model-scope"]').forEach(button => {
    button.addEventListener('click', () => closeKeyModelScopeModal());
  });
  modal.querySelector('[data-action="confirm-key-model-scope"]')?.addEventListener('click', confirmKeyModelScope);
  document.getElementById('detectKeyModelScopeBtn')?.addEventListener('click', detectKeyModelScope);
  document.getElementById('keyModelScopeAll')?.addEventListener('change', () => {
    keyModelScopeAuto = false;
    syncKeyModelScopeControls();
  });
  document.getElementById('keyModelScopeToggleAll')?.addEventListener('change', event => {
    setVisibleKeyModelScopeChecked(event.target.checked);
  });
  document.getElementById('keyModelScopeList')?.addEventListener('change', () => {
    keyModelScopeAuto = false;
    updateKeyModelScopeSelectionCount();
  });
  document.getElementById('keyModelScopeSearch')?.addEventListener('input', event => {
    filterKeyModelScopeOptions(event.target.value);
  });
  modal.addEventListener('click', event => {
    if (event.target === modal) closeKeyModelScopeModal();
  });
  document.addEventListener('keydown', event => {
    if (!modal.classList.contains('show')) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      closeKeyModelScopeModal();
      return;
    }
    if (event.key !== 'Tab') return;
    const focusable = Array.from(modal.querySelectorAll('button:not([disabled]), input:not([disabled])'))
      .filter(element => !element.closest('[hidden]'));
    if (focusable.length === 0) return;
    const first = focusable[0];
    const last = focusable[focusable.length - 1];
    if (event.shiftKey && document.activeElement === first) {
      event.preventDefault();
      last.focus();
    } else if (!event.shiftKey && document.activeElement === last) {
      event.preventDefault();
      first.focus();
    }
  }, true);
  modal.dataset.bound = '1';
}

function getKeyTableContainer() {
  return document.querySelector('#inlineKeyTableBody')?.closest('.inline-table-container') || null;
}

function getKeyTableViewportHeight(container = getKeyTableContainer()) {
  if (!container) return VIRTUAL_SCROLL_CONFIG.CONTAINER_HEIGHT;
  return container.clientHeight > 0 ? container.clientHeight : VIRTUAL_SCROLL_CONFIG.CONTAINER_HEIGHT;
}

const CHANNEL_EDITOR_TABLE_LAYOUT = {
  KEY_MIN_ROWS: 1,
  KEY_MAX_ROWS: 8
};

let channelEditorLayoutRafId = null;

function clampChannelEditorRows(value, min, max) {
  const numberValue = Number(value);
  if (!Number.isFinite(numberValue)) return min;
  return Math.min(max, Math.max(min, Math.ceil(numberValue)));
}

function getVisibleKeyCountForLayout() {
  if (typeof getVisibleKeyIndices === 'function') {
    return getVisibleKeyIndices().length;
  }
  return Array.isArray(inlineKeyTableData) ? inlineKeyTableData.length : 0;
}

function scheduleChannelEditorTableSizingSync() {
  if (channelEditorLayoutRafId) return;
  const run = () => {
    channelEditorLayoutRafId = null;
    syncChannelEditorTableSizing();
  };
  if (typeof requestAnimationFrame === 'function') {
    channelEditorLayoutRafId = requestAnimationFrame(run);
    return;
  }
  run();
}

function syncChannelEditorTableSizing() {
  const body = document.querySelector('#channelModal .channel-editor-body');
  if (!body) return;

  const visibleKeyCount = getVisibleKeyCountForLayout();
  const keyRows = clampChannelEditorRows(
    visibleKeyCount || CHANNEL_EDITOR_TABLE_LAYOUT.KEY_MIN_ROWS,
    CHANNEL_EDITOR_TABLE_LAYOUT.KEY_MIN_ROWS,
    CHANNEL_EDITOR_TABLE_LAYOUT.KEY_MAX_ROWS
  );
  body.style.setProperty('--channel-editor-key-visible-rows', String(keyRows));
  getKeyTableContainer()?.classList.toggle('is-scrollable', visibleKeyCount > CHANNEL_EDITOR_TABLE_LAYOUT.KEY_MAX_ROWS);

  if (typeof requestAnimationFrame === 'function') {
    requestAnimationFrame(() => refreshVirtualKeyRows());
  } else {
    refreshVirtualKeyRows();
  }
}

function calculateVisibleRange(totalItems, container = getKeyTableContainer()) {
  const { ROW_HEIGHT, BUFFER_SIZE } = VIRTUAL_SCROLL_CONFIG;
  const { scrollTop } = virtualScrollState;
  const viewportHeight = getKeyTableViewportHeight(container);

  const visibleRowCount = Math.ceil(viewportHeight / ROW_HEIGHT);
  const startIndex = Math.floor(scrollTop / ROW_HEIGHT);

  const visibleStart = Math.max(0, startIndex - BUFFER_SIZE);
  const visibleEnd = Math.min(
    totalItems,
    startIndex + visibleRowCount + BUFFER_SIZE
  );

  return { visibleStart, visibleEnd };
}

function shouldUseKeyVirtualScroll() {
  return !(window.matchMedia && window.matchMedia('(max-width: 768px)').matches);
}

function renderVirtualRows(tbody, visibleStart, visibleEnd, filteredIndices) {
  const { ROW_HEIGHT } = VIRTUAL_SCROLL_CONFIG;

  tbody.innerHTML = '';

  if (visibleStart > 0) {
    const topSpacer = document.createElement('tr');
    topSpacer.innerHTML = `<td colspan="8" style="height: ${visibleStart * ROW_HEIGHT}px; padding: 0; border: none;"></td>`;
    tbody.appendChild(topSpacer);
  }

  for (let i = visibleStart; i < visibleEnd; i++) {
    const actualIndex = filteredIndices[i];
    const row = createKeyRow(actualIndex);
    if (row) tbody.appendChild(row);
  }

  if (visibleEnd < filteredIndices.length) {
    const bottomSpacer = document.createElement('tr');
    const bottomHeight = (filteredIndices.length - visibleEnd) * ROW_HEIGHT;
    bottomSpacer.innerHTML = `<td colspan="8" style="height: ${bottomHeight}px; padding: 0; border: none;"></td>`;
    tbody.appendChild(bottomSpacer);
  }
}

/**
 * 构建Key行的冷却状态HTML
 * @param {number} index - Key索引
 * @returns {string} 冷却状态HTML
 */
function buildCooldownHtml(index) {
  const keyCooldown = currentChannelKeyCooldowns.find(kc => kc.key_index === index);
  if (keyCooldown && keyCooldown.disabled) {
    // 与 URL 表的禁用徽章保持一致：橙色圆点 + 文字
    return '<span class="inline-url-status-badge inline-url-status-badge--disabled">'
      + '<span class="inline-url-status-dot inline-url-status-dot--disabled"></span>'
      + `${window.t('channels.statusDisabled')}</span>`;
  }
  if (keyCooldown && keyCooldown.cooldown_remaining_ms > 0) {
    const cooldownText = typeof formatCooldownRecoveryTime === 'function'
      ? formatCooldownRecoveryTime(keyCooldown.cooldown_remaining_ms, 'channels.status.daysHoursUntilRecovery')
      : humanizeMS(keyCooldown.cooldown_remaining_ms);
    const tpl = document.getElementById('tpl-cooldown-badge');
    return tpl ? tpl.innerHTML.replaceAll('{{text}}', cooldownText) : window.t('channels.cooldownBadge', { time: cooldownText });
  }
  const normalTpl = document.getElementById('tpl-key-normal-status');
  return normalTpl ? normalTpl.innerHTML : `<span class="key-status-normal">✓ ${window.t('channels.statusNormal')}</span>`;
}

/**
 * 构建Key行的操作按钮HTML
 * @param {number} index - Key索引
 * @returns {string} 操作按钮HTML
 */
function buildActionsHtml(index) {
  const keyCooldown = currentChannelKeyCooldowns.find(kc => kc.key_index === index);
  const isDisabled = keyCooldown && keyCooldown.disabled;
  const toggleTitle = isDisabled ? window.t('channels.enableThisKey') : window.t('channels.disableThisKey');
  // 图标语义与 URL 表保持一致：图标表示「当前状态」，title 表示点击后的动作
  const toggleIcon = isDisabled
    ? '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" xmlns="http://www.w3.org/2000/svg"><circle cx="12" cy="12" r="10"/><line x1="4.93" y1="4.93" x2="19.07" y2="19.07"/></svg>'
    : '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" xmlns="http://www.w3.org/2000/svg"><path d="M22 11.08V12a10 10 0 1 1-5.93-9.14"/><polyline points="22 4 12 14.01 9 11.01"/></svg>';
  // 开关按钮与同行其他按钮（复制/测试/删除）保持一致的中性灰色风格，
  // 状态语义仅由图标形状（🚫/✓）和 tooltip 表达
  const toggleBtn = `<button type="button" class="key-action-btn" data-action="toggle-disabled" data-index="${index}"
    title="${toggleTitle}"
    style="width: 26px; height: 26px; border-radius: 6px; border: 1px solid var(--surface-border-strong); background: var(--surface-bg-strong); color: var(--neutral-500); cursor: pointer; transition: color 0.15s, background-color 0.15s, border-color 0.15s; display: inline-flex; align-items: center; justify-content: center; padding: 0;">${toggleIcon}</button>`;

  const tpl = document.getElementById('tpl-key-actions');
  if (tpl) {
    const tplHtml = tpl.innerHTML.replace(/\{\{index\}\}/g, String(index));
    return tplHtml.replace('</div>', toggleBtn + '</div>');
  }
  return toggleBtn;
}

/**
 * 使用模板引擎创建Key行元素
 * @param {number} index - Key在数据数组中的索引
 * @returns {HTMLElement} 表格行元素
 */
function createKeyRow(index) {
  const keyRow = normalizeInlineKeyRow(inlineKeyTableData[index]);
  inlineKeyTableData[index] = keyRow;
  const isSelected = selectedKeyIndices.has(index);
  const scopeWasEmptied = keyRow.model_scope_empty === true;

  // 准备模板数据
  const rowData = {
    index: index,
    displayIndex: index + 1,
    key: keyRow.api_key || '',
    note: keyRow.note || '',
    modelScopeLabel: scopeWasEmptied
      ? window.t('channels.keyModelsNoneShort')
      : keyRow.allowed_models.length === 0
      ? window.t('channels.keyModelsAllShort')
      : window.t('channels.keyModelsCountShort', { count: keyRow.allowed_models.length }),
    modelScopeTitle: scopeWasEmptied
      ? window.t('channels.keyModelsNoneTitle')
      : keyRow.allowed_models.length === 0
      ? window.t('channels.keyModelsAllTitle')
      : window.t('channels.keyModelsRestrictedTitle', { count: keyRow.allowed_models.length }),
    inputType: inlineKeyVisible ? 'text' : 'password',
    cooldownHtml: buildCooldownHtml(index),
    actionsHtml: buildActionsHtml(index),
    mobileLabelKey: window.t('channels.modal.apiKey'),
    mobileLabelNote: window.t('channels.modal.keyNote'),
    mobileLabelStatus: window.t('common.status'),
    mobileLabelActions: window.t('common.actions'),
    mobileLabelMultiplier: window.t('channels.costMultiplier'),
    costMultiplier: keyRow.cost_multiplier,
    priority: keyRow.priority,
    priorityLabel: window.t('channels.keyPriority'),
    priorityHint: window.t('channels.keyPriorityHint'),
    weight: keyRow.weight,
    weightLabel: window.t('channels.keyWeight'),
    weightHint: window.t('channels.keyWeightHint'),
    fetchRateTitle: window.t('channels.fetchRateTitle'),
    fetchRateLabel: window.t('channels.fetchRate'),
    notePlaceholder: window.t('channels.keyNotePlaceholder')
  };

  // 使用模板引擎渲染
  const row = TemplateEngine.render('tpl-key-row', rowData);
  if (!row) return null;

  const fetchRateButton = row.querySelector('[data-action="fetch-rate"]');
  if (fetchRateButton) fetchRateButton.hidden = !canFetchInlineKeyRate();

  // 禁用状态：输入框只读（不设整行半透明，与 URL 表保持一致，状态通过徽章/开关颜色表达）
  const keyCooldown = currentChannelKeyCooldowns.find(kc => kc.key_index === index);
  if (keyCooldown && keyCooldown.disabled) {
    const input = row.querySelector('.inline-key-input');
    if (input) input.readOnly = true;
  }

  if (isChannelKeyEditorReadOnly()) {
    const keyInput = row.querySelector('.inline-key-input');
    const noteInput = row.querySelector('.inline-key-note-input');
    const priorityInput = row.querySelector('.inline-key-priority-input');
    if (priorityInput) priorityInput.disabled = true;
    const weightInput = row.querySelector('.inline-key-weight-input');
    if (weightInput) weightInput.disabled = true;
    const checkbox = row.querySelector('.key-checkbox');
    if (keyInput) keyInput.readOnly = true;
    if (noteInput) noteInput.readOnly = true;
    if (checkbox) checkbox.disabled = true;
    row.querySelectorAll('[data-action="delete"], [data-action="toggle-disabled"], [data-action="models"]').forEach(button => {
      button.hidden = false;
      button.disabled = true;
    });
  }

  // 设置选中状态
  const checkbox = row.querySelector('.key-checkbox');
  if (checkbox && isSelected) {
    checkbox.checked = true;
  }

  return row;
}

function refreshVirtualKeyRows(container = getKeyTableContainer()) {
  const tbody = document.getElementById('inlineKeyTableBody');
  if (!tbody || !container || !virtualScrollState.enabled || !virtualScrollState.filteredIndices.length) return;

  virtualScrollState.scrollTop = container.scrollTop;
  const { visibleStart, visibleEnd } = calculateVisibleRange(virtualScrollState.filteredIndices.length, container);

  if (visibleStart !== virtualScrollState.visibleStart ||
    visibleEnd !== virtualScrollState.visibleEnd) {
    virtualScrollState.visibleStart = visibleStart;
    virtualScrollState.visibleEnd = visibleEnd;
    renderVirtualRows(tbody, visibleStart, visibleEnd, virtualScrollState.filteredIndices);
  }
}

function handleVirtualScroll(event) {
  const container = event.target;
  virtualScrollState.scrollTop = container.scrollTop;

  if (virtualScrollState.rafId) {
    cancelAnimationFrame(virtualScrollState.rafId);
  }

  virtualScrollState.rafId = requestAnimationFrame(() => {
    refreshVirtualKeyRows(container);
  });
}

function initVirtualScroll() {
  const tableContainer = getKeyTableContainer();
  if (tableContainer) {
    tableContainer.removeEventListener('scroll', handleVirtualScroll);
    tableContainer.addEventListener('scroll', handleVirtualScroll, { passive: true });

    if (virtualScrollState.resizeObserver) {
      virtualScrollState.resizeObserver.disconnect();
      virtualScrollState.resizeObserver = null;
    }
    if (typeof ResizeObserver === 'function') {
      virtualScrollState.resizeObserver = new ResizeObserver(() => refreshVirtualKeyRows(tableContainer));
      virtualScrollState.resizeObserver.observe(tableContainer);
    }
    requestAnimationFrame(() => refreshVirtualKeyRows(tableContainer));
  }
}

function cleanupVirtualScroll() {
  const tableContainer = getKeyTableContainer();
  if (tableContainer) {
    tableContainer.removeEventListener('scroll', handleVirtualScroll);
  }
  if (virtualScrollState.rafId) {
    cancelAnimationFrame(virtualScrollState.rafId);
    virtualScrollState.rafId = null;
  }
  if (virtualScrollState.resizeObserver) {
    virtualScrollState.resizeObserver.disconnect();
    virtualScrollState.resizeObserver = null;
  }
}

// 草稿保存原始索引；排序只改优先级，不重建 Key 或更改其冷却状态。
let keySortIndices = null;

function openKeySortModal() {
  if (isChannelKeyEditorReadOnly()) return;
  const rows = getInlineKeyRows();
  keySortIndices = rows.map((_, index) => index)
    .filter(index => rows[index].api_key)
    .sort((a, b) => rows[b].priority - rows[a].priority || a - b);
  if (keySortIndices.length < 2) {
    keySortIndices = null;
    return;
  }
  const dialog = document.getElementById('keySortModal');
  if (!dialog.dataset.bound) {
    dialog.dataset.bound = 'true';
    dialog.addEventListener('close', () => { keySortIndices = null; });
    dialog.addEventListener('keydown', event => {
      // 让原生 dialog 处理 Escape，避免同时关闭底层渠道编辑器。
      if (event.key === 'Escape') event.stopPropagation();
    });
    const list = document.getElementById('keySortList');
    let draggedItem = null;
    list.addEventListener('click', event => {
      const button = event.target.closest('[data-key-sort-move]');
      if (!button || !keySortIndices) return;
      const index = Number(button.closest('.sort-item').dataset.index);
      const from = keySortIndices.indexOf(index);
      const to = from + Number(button.dataset.keySortMove);
      if (to < 0 || to >= keySortIndices.length) return;
      keySortIndices.splice(to, 0, keySortIndices.splice(from, 1)[0]);
      renderKeySortList();
      const item = list.querySelector(`[data-index="${index}"]`);
      const nextButton = item.querySelector(`[data-key-sort-move="${button.dataset.keySortMove}"]`);
      (nextButton.disabled ? item.querySelector('button:not(:disabled)') : nextButton).focus();
    });
    list.addEventListener('dragstart', event => {
      if (event.target.closest('button')) {
        event.preventDefault();
        return;
      }
      draggedItem = event.target.closest('.sort-item');
      if (!draggedItem) return;
      draggedItem.classList.add('is-dragging');
      event.dataTransfer.effectAllowed = 'move';
      event.dataTransfer.setData('text/plain', draggedItem.dataset.index);
    });
    list.addEventListener('dragover', event => {
      if (!draggedItem) return;
      event.preventDefault();
      const after = Array.from(list.querySelectorAll('.sort-item:not(.is-dragging)'))
        .find(item => {
          const rect = item.getBoundingClientRect();
          return event.clientY < rect.top + rect.height / 2;
        });
      list.insertBefore(draggedItem, after || null);
    });
    list.addEventListener('drop', event => { event.preventDefault(); });
    list.addEventListener('dragend', () => {
      if (!draggedItem) return;
      draggedItem = null;
      if (!keySortIndices) return;
      keySortIndices = Array.from(list.querySelectorAll('.sort-item'), item => Number(item.dataset.index));
      renderKeySortList();
    });
  }
  renderKeySortList();
  dialog.showModal();
}

function renderKeySortList() {
  const list = document.getElementById('keySortList');
  list.replaceChildren();
  keySortIndices.forEach((index, position) => {
    const row = inlineKeyTableData[index];
    const maskedKey = row.api_key.length > 8 ? `${row.api_key.slice(0, 3)}…${row.api_key.slice(-4)}` : '••••••••';
    const item = TemplateEngine.render('tpl-key-sort-item', {
      index,
      label: `#${index + 1} ${maskedKey}(${row.note}${row.cost_multiplier}x)`,
      priority: row.priority,
      priorityLabel: window.t('channels.sort.currentPriority'),
      moveUp: window.t('channels.keySortMoveUp'),
      moveDown: window.t('channels.keySortMoveDown')
    });
    item.querySelector('[data-key-sort-move="-1"]').disabled = position === 0;
    item.querySelector('[data-key-sort-move="1"]').disabled = position === keySortIndices.length - 1;
    list.appendChild(item);
  });
}

function closeKeySortModal() {
  keySortIndices = null;
  document.getElementById('keySortModal').close();
}

function confirmKeySort() {
  if (!keySortIndices || isChannelKeyEditorReadOnly()) return;
  let changed = false;
  keySortIndices.forEach((index, position) => {
    const priority = (keySortIndices.length - position) * 10;
    if (inlineKeyTableData[index].priority !== priority) {
      inlineKeyTableData[index].priority = priority;
      changed = true;
    }
  });
  closeKeySortModal();
  if (changed) {
    renderInlineKeyTable();
    markChannelFormDirty();
  }
}

/**
 * 初始化Key表格事件委托 (替代inline onclick)
 */
function initKeyTableEventDelegation() {
  const tbody = document.getElementById('inlineKeyTableBody');
  if (!tbody || tbody.dataset.delegated) return;

  tbody.dataset.delegated = 'true';
  // 事件委托：处理所有按钮和输入事件
  tbody.addEventListener('click', (e) => {
    // 处理操作按钮点击
    const actionBtn = e.target.closest('.key-action-btn');
    if (actionBtn) {
      const action = actionBtn.dataset.action;
      const index = parseInt(actionBtn.dataset.index);
      if (action === 'copy') copyKeyToClipboard(index);
      else if (action === 'delete') deleteInlineKey(index);
      else if (action === 'toggle-disabled') toggleKeyDisabled(index);
      else if (action === 'models') openKeyModelScopeModal(index, actionBtn);
      else if (action === 'fetch-rate') fetchKeyRate(index, actionBtn);
      return;
    }

    // 处理复选框点击
    const checkbox = e.target.closest('.key-checkbox');
    if (checkbox) {
      const index = parseInt(checkbox.dataset.index);
      toggleKeySelection(index, checkbox.checked);
    }
  });

  // 处理输入框变更
  tbody.addEventListener('change', (e) => {
    const multiplierInput = e.target.closest('.inline-key-multiplier-input');
    if (multiplierInput) {
      const index = parseInt(multiplierInput.dataset.index);
      updateInlineKeyCostMultiplier(index, multiplierInput.value);
      return;
    }
    if (isChannelKeyEditorReadOnly()) return;
    const priorityInput = e.target.closest('.inline-key-priority-input');
    if (priorityInput) {
      updateInlineKeyPriority(Number(priorityInput.dataset.index), priorityInput.value);
      return;
    }
    const weightInput = e.target.closest('.inline-key-weight-input');
    if (weightInput) {
      updateInlineKeyWeight(Number(weightInput.dataset.index), weightInput.value);
      return;
    }
    const input = e.target.closest('.inline-key-input');
    if (input) {
      const index = parseInt(input.dataset.index);
      updateInlineKey(index, input.value);
      return;
    }
    const noteInput = e.target.closest('.inline-key-note-input');
    if (noteInput) {
      const index = parseInt(noteInput.dataset.index);
      updateInlineKeyNote(index, noteInput.value);
      return;
    }
  });

  // 处理输入框焦点样式
  tbody.addEventListener('focusin', (e) => {
    const input = e.target.closest('.inline-key-input, .inline-key-note-input, .inline-key-multiplier-input, .inline-key-priority-input, .inline-key-weight-input');
    if (input) {
      input.style.borderColor = 'var(--primary-500)';
      input.style.boxShadow = '0 0 0 3px rgba(59,130,246,0.1)';
    }
  });

  tbody.addEventListener('focusout', (e) => {
    const input = e.target.closest('.inline-key-input, .inline-key-note-input, .inline-key-multiplier-input, .inline-key-priority-input, .inline-key-weight-input');
    if (input) {
      input.style.borderColor = 'var(--neutral-300)';
      input.style.boxShadow = 'none';
    }
  });

  // 处理按钮悬停样式
  tbody.addEventListener('mouseover', (e) => {
    const btn = e.target.closest('.key-action-btn');
    if (btn) {
      const action = btn.dataset.action;
      if (action === 'copy') {
        btn.style.background = 'var(--success-50)';
        btn.style.borderColor = 'var(--success-300)';
        btn.style.color = 'var(--success-600)';
      } else if (action === 'delete') {
        btn.style.background = 'var(--error-50)';
        btn.style.borderColor = 'var(--error-300)';
        btn.style.color = 'var(--error-600)';
      }
    }
  });

  tbody.addEventListener('mouseout', (e) => {
    const btn = e.target.closest('.key-action-btn');
    if (btn) {
      btn.style.background = 'var(--surface-bg-strong)';
      btn.style.borderColor = 'var(--surface-border-strong)';
      btn.style.color = 'var(--neutral-500)';
    }
  });
}

function renderInlineKeyTable() {
  const tbody = document.getElementById('inlineKeyTableBody');

  syncInlineKeyControls();
  tbody.innerHTML = '';

  // 初始化事件委托
  initKeyTableEventDelegation();
  initKeyModelScopeModalEvents();

  if (inlineKeyTableData.length === 0) {
    const emptyRow = TemplateEngine.render('tpl-key-empty', {
      message: window.t('channels.noApiKey')
    });
    if (emptyRow) tbody.appendChild(emptyRow);
    cleanupVirtualScroll();
    virtualScrollState.enabled = false;
    syncChannelEditorTableSizing();
    return;
  }

  const visibleIndices = getVisibleKeyIndices();
  syncChannelEditorTableSizing();

  if (visibleIndices.length === 0) {
    let filterMessage;
    if (currentKeyStatusFilter === 'normal') filterMessage = window.t('channels.noNormalKeys');
    else if (currentKeyStatusFilter === 'disabled') filterMessage = window.t('channels.noDisabledKeys');
    else filterMessage = window.t('channels.noCooldownKeys');
    const emptyRow = TemplateEngine.render('tpl-key-empty', { message: filterMessage });
    if (emptyRow) tbody.appendChild(emptyRow);
    cleanupVirtualScroll();
    virtualScrollState.enabled = false;
    syncChannelEditorTableSizing();
    return;
  }

  if (!shouldUseKeyVirtualScroll()) {
    cleanupVirtualScroll();
    virtualScrollState.enabled = false;
    virtualScrollState.filteredIndices = visibleIndices;
    virtualScrollState.visibleStart = 0;
    virtualScrollState.visibleEnd = visibleIndices.length;

    const fragment = document.createDocumentFragment();
    visibleIndices.forEach(index => {
      const row = createKeyRow(index);
      if (row) fragment.appendChild(row);
    });

    tbody.innerHTML = '';
    tbody.appendChild(fragment);
  } else {
    virtualScrollState.enabled = true;
    const shouldResetScroll = !virtualScrollState.filteredIndices ||
      virtualScrollState.filteredIndices.length !== visibleIndices.length;
    if (shouldResetScroll) {
      virtualScrollState.scrollTop = 0;
    }
    virtualScrollState.filteredIndices = visibleIndices;

    const { visibleStart, visibleEnd } = calculateVisibleRange(visibleIndices.length);
    virtualScrollState.visibleStart = visibleStart;
    virtualScrollState.visibleEnd = visibleEnd;

    renderVirtualRows(tbody, visibleStart, visibleEnd, visibleIndices);
    initVirtualScroll();

    // 同步容器滚动位置
    if (shouldResetScroll) {
      const tableContainer = tbody.closest('.inline-table-container');
      if (tableContainer) {
        tableContainer.scrollTop = 0;
      }
    }
  }

  updateSelectAllCheckbox();
  updateBatchDeleteButton();

  // Translate dynamically rendered elements
  if (window.i18n && window.i18n.translatePage) {
    window.i18n.translatePage(tbody);
  }
}

/**
 * @brief 在渠道草稿中添加一个空 Key，并将新行滚动到可见范围后聚焦。
 * @note 凭证渠道不添加；重置状态筛选以显示新行，保留已有 Key 与选中状态，并标记草稿未保存。
 */
function addInlineKey() {
  if (isChannelKeyEditorReadOnly()) return;
  const newIndex = inlineKeyTableData.length;
  inlineKeyTableData.push(makeInlineKeyRow());
  resetModalKeyStatusFilter();
  renderInlineKeyTable();
  markChannelFormDirty();

  setTimeout(() => {
    const container = getKeyTableContainer();
    if (container && virtualScrollState.enabled) {
      const position = virtualScrollState.filteredIndices.indexOf(newIndex);
      container.scrollTop = position * VIRTUAL_SCROLL_CONFIG.ROW_HEIGHT;
      refreshVirtualKeyRows(container);
    }
    document.querySelector(`.inline-key-input[data-index="${newIndex}"]`)?.focus();
  }, 0);
}

function toggleInlineKeyVisibility() {
  inlineKeyVisible = !inlineKeyVisible;
  const eyeIcon = document.getElementById('inlineEyeIcon');
  const eyeOffIcon = document.getElementById('inlineEyeOffIcon');

  if (inlineKeyVisible) {
    eyeIcon.style.display = 'none';
    eyeOffIcon.style.display = 'block';
  } else {
    eyeIcon.style.display = 'block';
    eyeOffIcon.style.display = 'none';
  }

  renderInlineKeyTable();
}

function updateInlineKey(index, value) {
  if (isChannelKeyEditorReadOnly()) return;
  const nextValue = value.trim();
  const row = normalizeInlineKeyRow(inlineKeyTableData[index]);
  if (row.api_key === nextValue) return;

  row.api_key = nextValue;
  delete row.detected_models;
  row.model_scope_auto = false;
  inlineKeyTableData[index] = row;
  markChannelFormDirty();
  syncInlineKeyControls();
}

function updateInlineKeyNote(index, value) {
  if (isChannelKeyEditorReadOnly()) return;
  const nextValue = value.trim();
  const row = normalizeInlineKeyRow(inlineKeyTableData[index]);
  if (row.note === nextValue) return;

  row.note = nextValue;
  inlineKeyTableData[index] = row;
  markChannelFormDirty();
}

function updateInlineKeyPriority(index, value) {
  if (isChannelKeyEditorReadOnly()) return;
  const row = normalizeInlineKeyRow(inlineKeyTableData[index]);
  const priority = Number(value);
  if (row.priority === priority) return;
  row.priority = priority;
  inlineKeyTableData[index] = row;
  markChannelFormDirty();
}

/**
 * @brief 记录 Key 行权重输入
 * @param index Key 行下标
 * @param value 输入框原始值；空串表示自动（0），非法值留给保存时校验
 */
function updateInlineKeyWeight(index, value) {
  if (isChannelKeyEditorReadOnly()) return;
  const row = normalizeInlineKeyRow(inlineKeyTableData[index]);
  const weight = value.trim() === '' ? 0 : Number(value);
  if (row.weight === weight) return;
  row.weight = weight;
  inlineKeyTableData[index] = row;
  markChannelFormDirty();
}

function updateInlineKeyCostMultiplier(index, value) {
  const nextValue = normalizeKeyCostMultiplier(value);
  const row = normalizeInlineKeyRow(inlineKeyTableData[index]);
  if (row.cost_multiplier === nextValue) return;

  row.cost_multiplier = nextValue;
  inlineKeyTableData[index] = row;
  markChannelFormDirty();
}

async function refreshKeyCooldownStatus() {
  if (!editingChannelId) return;

  try {
    const apiKeys = (await fetchDataWithAuth(`/admin/channels/${editingChannelId}/keys`)) || [];

    if (inlineKeyTableData.length === 0) {
      inlineKeyTableData = [makeInlineKeyRow()];
    }

    const now = Date.now();
    const metaByKey = new Map();
    apiKeys.forEach(apiKey => {
      const key = typeof apiKey === 'string' ? apiKey : (apiKey && apiKey.api_key) || '';
      if (!key) return;
      const cooldownUntilSeconds = apiKey && typeof apiKey === 'object'
        ? Number(apiKey.cooldown_until || 0)
        : 0;
      const cooldownUntilMs = Number.isFinite(cooldownUntilSeconds) ? cooldownUntilSeconds * 1000 : 0;
      const remainingMs = Math.max(0, cooldownUntilMs - now);
      const disabled = apiKey && typeof apiKey === 'object' ? Boolean(apiKey.disabled) : false;
      metaByKey.set(key, { remainingMs, disabled });
    });

    currentChannelKeyCooldowns = getInlineKeyRows().map((row, index) => {
      const key = row.api_key;
      const meta = metaByKey.get(key);
      return {
        key_index: index,
        cooldown_remaining_ms: meta ? meta.remainingMs : 0,
        disabled: meta ? meta.disabled : false
      };
    });

    const tableContainer = document.querySelector('#inlineKeyTableBody').closest('.inline-table-container');
    const savedScrollTop = tableContainer ? tableContainer.scrollTop : 0;

    renderInlineKeyTable();

    if (tableContainer && virtualScrollState.enabled) {
      setTimeout(() => {
        tableContainer.scrollTop = savedScrollTop;
        virtualScrollState.scrollTop = savedScrollTop;
        handleVirtualScroll({ target: tableContainer });
      }, 0);
    }
  } catch (e) {
    console.error('Refresh cooldown status failed', e);
  }
}

/**
 * 复制Key到剪贴板
 * @param {number} index - Key在数据数组中的索引
 */
function copyKeyToClipboard(index) {
  const keyText = getInlineKeyValue(index);
  if (!keyText) return;

  window.copyToClipboard(keyText).then(() => {
    if (window.showSuccess) window.showSuccess(window.t('channels.keyCopied'));
  }).catch(() => {
    if (window.showError) window.showError(window.t('channels.keyCopyFailed'));
  });
}

function deleteInlineKeysAtIndices(indices) {
  const tableContainer = document.querySelector('#inlineKeyTableBody').closest('.inline-table-container');
  const scrollTop = tableContainer ? tableContainer.scrollTop : 0;

  indices.forEach(index => {
    inlineKeyTableData.splice(index, 1);

    currentChannelKeyCooldowns = currentChannelKeyCooldowns
      .filter(kc => kc.key_index !== index)
      .map(kc => kc.key_index > index ? { ...kc, key_index: kc.key_index - 1 } : kc);
  });

  selectedKeyIndices.clear();
  updateBatchDeleteButton();

  renderInlineKeyTable();
  markChannelFormDirty();

  setTimeout(() => {
    if (tableContainer) {
      tableContainer.scrollTop = Math.min(scrollTop, tableContainer.scrollHeight - tableContainer.clientHeight);
    }
  }, 50);
}

async function deleteInlineKey(index) {
  if (isChannelKeyEditorReadOnly()) return;
  if (inlineKeyTableData.length === 1) {
    window.showNotification(window.t('channels.keepOneKey'), 'warning');
    return;
  }

  if (await window.showConfirm({ message: window.t('channels.confirmDeleteKey', { index: index + 1 }), danger: true })) {
    deleteInlineKeysAtIndices([index]);
  }
}

function toggleKeySelection(index, checked) {
  if (isChannelKeyEditorReadOnly()) return;
  if (checked) {
    selectedKeyIndices.add(index);
  } else {
    selectedKeyIndices.delete(index);
  }
  updateBatchDeleteButton();
  updateSelectAllCheckbox();
}

function toggleSelectAllKeys(checked) {
  if (isChannelKeyEditorReadOnly()) return;
  selectedKeyIndices.clear();

  if (checked) {
    const visibleIndices = getVisibleKeyIndices();
    visibleIndices.forEach(index => selectedKeyIndices.add(index));
  }

  updateBatchDeleteButton();
  renderInlineKeyTable();
}

function updateBatchDeleteButton() {
  const btn = document.getElementById('batchDeleteKeysBtn');
  if (!btn) return;

  const count = selectedKeyIndices.size;
  const textSpan = btn.querySelector('span');

  if (isChannelKeyEditorReadOnly()) {
    btn.disabled = true;
    btn.style.cursor = 'not-allowed';
    btn.style.opacity = '0.5';
    updateExportButton(0);
    return;
  }

  if (count > 0) {
    btn.disabled = false;
    if (textSpan) textSpan.textContent = window.t('channels.deleteSelectedCount', { count });
    btn.style.cursor = 'pointer';
    btn.style.opacity = '1';
    btn.style.background = 'linear-gradient(135deg, var(--error-50) 0%, var(--error-200) 100%)';
    btn.style.borderColor = 'var(--error-300)';
    btn.style.color = 'var(--error-600)';
  } else {
    btn.disabled = true;
    if (textSpan) textSpan.textContent = window.t('channels.deleteSelected');
    btn.style.cursor = 'not-allowed';
    btn.style.opacity = '0.5';
    btn.style.background = '';
    btn.style.borderColor = '';
    btn.style.color = '';
  }

  // 同步更新导出按钮状态
  updateExportButton(count);
}

function updateSelectAllCheckbox() {
  const checkbox = document.getElementById('selectAllKeys');
  if (!checkbox) return;

  const visibleIndices = getVisibleKeyIndices();
  const allSelected = visibleIndices.length > 0 &&
    visibleIndices.every(index => selectedKeyIndices.has(index));

  checkbox.checked = allSelected;
  checkbox.indeterminate = !allSelected &&
    visibleIndices.some(index => selectedKeyIndices.has(index));
}

async function batchDeleteSelectedKeys() {
  if (isChannelKeyEditorReadOnly()) return;
  const count = selectedKeyIndices.size;
  if (count === 0) return;

  if (inlineKeyTableData.length - count < 1) {
    window.showNotification(window.t('channels.keepOneKey'), 'warning');
    return;
  }

  if (!await window.showConfirm({ message: window.t('channels.confirmBatchDeleteKeys', { count }), danger: true })) {
    return;
  }

  const indicesToDelete = Array.from(selectedKeyIndices).sort((a, b) => b - a);
  deleteInlineKeysAtIndices(indicesToDelete);
}

function filterKeysByStatus(status) {
  currentKeyStatusFilter = status;
  renderInlineKeyTable();
  updateSelectAllCheckbox();
}

function getVisibleKeyIndices() {
  const indices = inlineKeyTableData.map((_, index) => index)
    .sort((a, b) => inlineKeyTableData[b].priority - inlineKeyTableData[a].priority || a - b);
  if (currentKeyStatusFilter === 'all') {
    return indices;
  }

  return indices
    .map(index => {
      const keyCooldown = currentChannelKeyCooldowns.find(kc => kc.key_index === index);
      const isCoolingDown = keyCooldown && keyCooldown.cooldown_remaining_ms > 0;
      const isDisabled = keyCooldown && keyCooldown.disabled;

      if (currentKeyStatusFilter === 'normal' && !isCoolingDown && !isDisabled) {
        return index;
      }
      if (currentKeyStatusFilter === 'cooldown' && isCoolingDown) {
        return index;
      }
      if (currentKeyStatusFilter === 'disabled' && isDisabled) {
        return index;
      }
      return null;
    })
    .filter(index => index !== null);
}

function confirmInlineKeyImport() {
  if (isChannelKeyEditorReadOnly()) return;
  const textarea = document.getElementById('keyImportTextarea');
  const input = textarea.value.trim();

  if (!input) {
    window.showNotification(window.t('channels.enterAtLeastOneKey'), 'warning');
    return;
  }

  const newKeys = parseKeys(input);

  if (newKeys.length === 0) {
    window.showNotification(window.t('channels.noValidKeyParsed'), 'warning');
    return;
  }

  const existingKeys = new Set(getInlineKeyValues().filter(Boolean));
  let addedCount = 0;

  newKeys.forEach(key => {
    if (!existingKeys.has(key)) {
      inlineKeyTableData.push(makeInlineKeyRow(key));
      existingKeys.add(key);
      addedCount++;
    }
  });

  closeKeyImportModal();
  renderInlineKeyTable();
  if (addedCount > 0) markChannelFormDirty();

  const duplicates = newKeys.length - addedCount;
  const msg = duplicates > 0
    ? window.t('channels.keyImportDuplicates', { added: addedCount, duplicates })
    : window.t('channels.keyImportSuccess', { added: addedCount });
  window.showNotification(msg, 'success');
}

function openKeyImportModal() {
  if (isChannelKeyEditorReadOnly()) return;
  document.getElementById('keyImportTextarea').value = '';
  document.getElementById('keyImportPreviewContent').classList.add('hidden');
  document.getElementById('keyImportModal').classList.add('show');
  setTimeout(() => document.getElementById('keyImportTextarea').focus(), 100);
}

function closeKeyImportModal() {
  document.getElementById('keyImportModal').classList.remove('show');
}

function setupKeyImportPreview() {
  const textarea = document.getElementById('keyImportTextarea');
  if (!textarea) return;

  textarea.addEventListener('input', () => {
    const input = textarea.value.trim();
    const previewContent = document.getElementById('keyImportPreviewContent');
    const countSpan = document.getElementById('keyImportCount');

    if (input) {
      const keys = parseKeys(input);
      if (keys.length > 0) {
        countSpan.textContent = keys.length;
        previewContent.classList.remove('hidden');
      } else {
        previewContent.classList.add('hidden');
      }
    } else {
      previewContent.classList.add('hidden');
    }
  });
}

// ============================================================
// Key 导出功能
// ============================================================

/**
 * 更新导出按钮状态
 * @param {number} count - 选中的 Key 数量
 */
function updateExportButton(count) {
  const btn = document.getElementById('exportKeysBtn');
  if (!btn) return;

  if (count > 0) {
    btn.disabled = false;
    btn.style.opacity = '1';
    btn.style.cursor = 'pointer';
  } else {
    btn.disabled = true;
    btn.style.opacity = '0.5';
    btn.style.cursor = 'not-allowed';
  }
}

/**
 * 打开导出对话框
 */
function openKeyExportModal() {
  if (selectedKeyIndices.size === 0) return;
  document.getElementById('keyExportModal').classList.add('show');
  updateExportPreview();
}

/**
 * 关闭导出对话框
 */
function closeKeyExportModal() {
  document.getElementById('keyExportModal').classList.remove('show');
}

/**
 * 更新预览内容
 */
function updateExportPreview() {
  const separator = document.querySelector('input[name="exportSeparator"]:checked').value;
  const keys = getSelectedKeys();
  const text = separator === 'newline' ? keys.join('\n') : keys.join(',');
  document.getElementById('keyExportPreview').value = text;
}

/**
 * 获取选中的 Keys
 * @returns {string[]} 选中的 Key 数组
 */
function getSelectedKeys() {
  return Array.from(selectedKeyIndices)
    .sort((a, b) => a - b)
    .map(index => getInlineKeyValue(index))
    .filter(key => key); // 过滤掉空值
}

/**
 * 复制导出内容到剪贴板
 */
function copyExportKeys() {
  const text = document.getElementById('keyExportPreview').value;
  const count = selectedKeyIndices.size;

  window.copyToClipboard(text).then(() => {
    if (window.showSuccess) window.showSuccess(window.t('channels.keysCopied', { count }));
    closeKeyExportModal();
  }).catch(() => {
    if (window.showError) window.showError(window.t('channels.keyCopyFailed'));
  });
}

/**
 * 导出为文件下载
 */
function downloadExportKeys() {
  const text = document.getElementById('keyExportPreview').value;
  const blob = new Blob([text], { type: 'text/plain;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = 'api-keys.txt';
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
  URL.revokeObjectURL(url);
  closeKeyExportModal();
}

async function toggleKeyDisabled(index) {
  if (isChannelKeyEditorReadOnly()) return;
  if (!editingChannelId) return;
  if (channelFormDirty) {
    window.showNotification(window.t('channels.saveBeforeToggleKeyDisabled'), 'error');
    return;
  }

  const keyCooldown = currentChannelKeyCooldowns.find(kc => kc.key_index === index);
  const isCurrentlyDisabled = keyCooldown && keyCooldown.disabled;
  const endpoint = isCurrentlyDisabled ? 'key-enable' : 'key-disable';

  try {
    await fetchDataWithAuth(`/admin/channels/${editingChannelId}/${endpoint}`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ key_index: index })
    });

    const row = normalizeInlineKeyRow(inlineKeyTableData[index]);
    if (row.model_scope_empty) {
      // The backend treats an explicit toggle as taking ownership of the
      // disabled state. Keep the editor aligned so a later save does not
      // re-submit the stale automatic empty-scope marker.
      delete row.model_scope_empty;
      inlineKeyTableData[index] = row;
    }

    await refreshKeyCooldownStatus();

    const action = isCurrentlyDisabled ? window.t('common.enabled') : window.t('common.disabled');
    window.showNotification(`Key #${index + 1} ${action}`, 'success');
  } catch (e) {
    console.error('Toggle key disabled failed', e);
    window.showNotification(window.t('common.operationFailed') + ': ' + e.message, 'error');
  }
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = {
    normalizeInlineKeyRow,
    updateInlineKey,
    normalizeKeyAllowedModels,
    pruneKeyAllowedModels,
    selectModelFetchKeyEntries,
    countConfiguredInlineKeys,
    openKeyModelScopeModal,
    closeKeyModelScopeModal,
    confirmKeyModelScope,
    detectKeyModelScope,
    initKeyModelScopeModalEvents,
    setVisibleKeyModelScopeChecked,
    updateKeyModelScopeSelectionCount,
    canFetchInlineKeyRate,
    toggleKeyDisabled
  };
}
