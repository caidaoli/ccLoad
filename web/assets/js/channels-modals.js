/**
 * @brief 当前复制草稿的源渠道，仅在保存时由服务端读取其已验证会话。
 */
let copyingChannelId = null;

/**
 * @brief 当前编辑表单读取时的 ETag，用于保护同一份渠道草稿。
 */
let channelEditorETag = null;

function setChannelModalTitle(i18nKey) {
  const titleEl = document.getElementById('modalTitle');
  if (!titleEl) return;

  titleEl.setAttribute('data-i18n', i18nKey);
  titleEl.textContent = window.t(i18nKey);
  titleEl.removeAttribute('title');
  setChannelDrawerIdentityVisible(false);
}

function setChannelDrawerIdentityVisible(visible) {
  ['channelDrawerAvatar', 'channelDrawerAuthBadge', 'channelDrawerStatus', 'channelDrawerMeta'].forEach(id => {
    const el = document.getElementById(id);
    if (el) el.hidden = !visible;
  });
}

function channelDrawerAuthLabel(authType) {
  if (!authType || authType === 'api_key') return window.t('channels.drawer.authApiKey');
  if (authType === 'system_one') return window.t('channels.authTypeSystemOne');
  return window.t('channels.drawer.authOAuth', { provider: channelAuthTypeFilterLabel(authType) });
}

function formatChannelDrawerDate(unixSeconds) {
  const date = new Date(Number(unixSeconds) * 1000);
  if (!unixSeconds || Number.isNaN(date.getTime())) return '';
  const pad = n => String(n).padStart(2, '0');
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}

// 编辑模式抽屉头部：名称取代"编辑渠道"标题，并展示认证类型、运行状态与统计摘要
function renderChannelDrawerIdentity(channel) {
  const titleEl = document.getElementById('modalTitle');
  if (!titleEl || !channel) return;
  titleEl.removeAttribute('data-i18n');
  titleEl.textContent = channel.name;
  titleEl.title = channel.name;

  const authType = channel.auth_type || 'api_key';
  const authLabel = channelDrawerAuthLabel(authType);

  const avatar = document.getElementById('channelDrawerAvatar');
  if (avatar) {
    const avatarType = channelAvatarType(channel);
    avatar.innerHTML = window.channelAvatarContentHTML(avatarType, channel.name);
    avatar.dataset.authType = avatarType;
  }

  const badge = document.getElementById('channelDrawerAuthBadge');
  if (badge) {
    badge.textContent = authLabel;
    badge.dataset.authType = authType;
  }

  const statusEl = document.getElementById('channelDrawerStatus');
  if (statusEl) {
    statusEl.dataset.cooling = Number(channel.cooldown_remaining_ms || 0) > 0 ? '1' : '';
    renderChannelDrawerStatus(!!channel.enabled);
  }

  const metaEl = document.getElementById('channelDrawerMeta');
  if (metaEl) {
    const parts = [window.t('channels.drawer.metaId', { id: channel.id })];
    const created = formatChannelDrawerDate(channel.created_at);
    if (created) parts.push(window.t('channels.drawer.metaCreated', { date: created }));
    const stats = typeof channelStatsById !== 'undefined' ? channelStatsById[channel.id] : null;
    const success = Number(stats?.success) || 0;
    const total = success + (Number(stats?.error) || 0);
    if (total > 0) {
      const range = typeof channelStatsRange !== 'undefined' ? channelStatsRange : 'today';
      parts.push(window.t('channels.drawer.metaRequests', {
        range: window.t(`index.timeRange.${range.replace(/_([a-z])/g, (_, c) => c.toUpperCase())}`),
        count: total.toLocaleString(),
        rate: (success / total * 100).toFixed(1)
      }));
    }
    metaEl.textContent = parts.join(' · ');
  }

  setChannelDrawerIdentityVisible(true);
}

// 启用开关切换时同步头部状态，冷却状态沿用打开抽屉时的快照
function renderChannelDrawerStatus(enabled) {
  const statusEl = document.getElementById('channelDrawerStatus');
  if (!statusEl) return;
  let state = 'normal';
  if (!enabled) state = 'disabled';
  else if (statusEl.dataset.cooling) state = 'cooldown';
  const labelKey = {
    normal: 'channels.status.normal',
    cooldown: 'channels.status.cooldown',
    disabled: 'channels.statusDisabled'
  }[state];
  statusEl.textContent = window.t(labelKey);
  statusEl.dataset.state = state;
}

function normalizeProtocolTransformMode(value) {
  const mode = String(value || '').trim().toLowerCase();
  return ['auto', 'upstream', 'local'].includes(mode) ? mode : 'auto';
}

let protocolTransformModeCombobox = null;
let quickAddChannelTrigger = null;
let quickAddChannelRequestVersion = 0;
let modelImportTrigger = null;
let modelImportTarget = 'channel';

function getProtocolTransformModeOptions() {
  return [
    { value: 'auto', label: window.t('channels.modal.protocolTransformModeAuto'), description: window.t('channels.modal.protocolTransformModeAutoHelp') },
    { value: 'upstream', label: window.t('channels.modal.protocolTransformModeUpstream'), description: window.t('channels.modal.protocolTransformModeUpstreamHelp') },
    { value: 'local', label: window.t('channels.modal.protocolTransformModeLocal'), description: window.t('channels.modal.protocolTransformModeLocalHelp') }
  ];
}

function getProtocolTransformModeLabel(value) {
  const mode = normalizeProtocolTransformMode(value);
  return getProtocolTransformModeOptions().find(option => option.value === mode)?.label || mode;
}

function getProtocolTransformModeHelp(value) {
  const mode = normalizeProtocolTransformMode(value);
  const keys = {
    auto: 'channels.modal.protocolTransformModeAutoHelp',
    upstream: 'channels.modal.protocolTransformModeUpstreamHelp',
    local: 'channels.modal.protocolTransformModeLocalHelp'
  };
  return window.t(keys[mode]);
}

function setProtocolTransformMode(value) {
  const mode = normalizeProtocolTransformMode(value);
  const hiddenInput = document.getElementById('protocolTransformModeValue');
  if (hiddenInput) hiddenInput.value = mode;
  protocolTransformModeCombobox?.setValue(mode, getProtocolTransformModeLabel(mode));
  const visibleInput = protocolTransformModeCombobox?.getInput();
  if (visibleInput) visibleInput.title = getProtocolTransformModeHelp(mode);
}

function getProtocolTransformMode() {
  const hiddenInput = document.getElementById('protocolTransformModeValue');
  return normalizeProtocolTransformMode(hiddenInput?.value || protocolTransformModeCombobox?.getValue());
}

async function ensureProtocolTransformModeCombobox(transformMode) {
  if (!protocolTransformModeCombobox) {
    protocolTransformModeCombobox = createSearchableCombobox({
      container: 'protocolTransformModeSelectContainer',
      inputId: 'protocolTransformModeInput',
      dropdownId: 'protocolTransformModeDropdown',
      minWidth: 0,
      dropdownMinWidth: 420,
      getOptions: getProtocolTransformModeOptions,
      initialValue: 'auto',
      initialLabel: getProtocolTransformModeLabel('auto'),
      onSelect: (value) => {
        setProtocolTransformMode(value);
        markChannelFormDirty();
      }
    });
  }

  setProtocolTransformMode(transformMode ?? getProtocolTransformMode());
  protocolTransformModeCombobox?.refresh();
}

if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('localechange', () => {
    setProtocolTransformMode(getProtocolTransformMode());
    protocolTransformModeCombobox?.refresh();
  });
}

function setScheduledCheckModelHint(i18nKey) {
  const hint = document.getElementById('channelScheduledCheckModelHint');
  if (!hint) return;
  hint.setAttribute('data-i18n', i18nKey);
  hint.textContent = window.t(i18nKey);
}

let scheduledCheckModelCombobox = null;

function getScheduledCheckModelNames() {
  const seen = new Set();
  return redirectTableData
    .filter(entry => entry && !entry.disabled)
    .map(entry => (entry.model ? entry.model.trim() : ''))
    .filter(name => {
      const key = name.toLowerCase();
      if (!name || seen.has(key)) return false;
      seen.add(key);
      return true;
    });
}

function getScheduledCheckModelDefaultLabel() {
  return window.t('channels.scheduledCheckModelDefault');
}

function scheduledCheckModelInputValueFromValue(value) {
  return value || getScheduledCheckModelDefaultLabel();
}

function getScheduledCheckModelOptions() {
  return [{ value: '', label: getScheduledCheckModelDefaultLabel() }].concat(
    getScheduledCheckModelNames().map(modelName => ({ value: modelName, label: modelName }))
  );
}

function ensureScheduledCheckModelCombobox() {
  if (scheduledCheckModelCombobox) return scheduledCheckModelCombobox;

  const hiddenInput = document.getElementById('channelScheduledCheckModel');
  const input = document.getElementById('channelScheduledCheckModelInput');
  const dropdown = document.getElementById('channelScheduledCheckModelDropdown');
  if (!hiddenInput || !input || !dropdown || typeof createSearchableCombobox !== 'function') return null;

  scheduledCheckModelCombobox = createSearchableCombobox({
    attachMode: true,
    inputId: 'channelScheduledCheckModelInput',
    dropdownId: 'channelScheduledCheckModelDropdown',
    initialValue: hiddenInput.value || '',
    initialLabel: scheduledCheckModelInputValueFromValue(hiddenInput.value || ''),
    getOptions: () => getScheduledCheckModelOptions(),
    onSelect: (value) => {
      hiddenInput.value = value;
      setScheduledCheckModelHint('channels.scheduledCheckModelHint');
    }
  });

  return scheduledCheckModelCombobox;
}

function syncScheduledCheckModelState() {
  const wrapper = document.getElementById('channelScheduledCheckModelWrapper');
  const hiddenInput = document.getElementById('channelScheduledCheckModel');
  const input = document.getElementById('channelScheduledCheckModelInput');
  const checkbox = document.getElementById('channelScheduledCheckEnabled');
  if (!wrapper || !hiddenInput || !input || !checkbox) return;

  const modelNames = getScheduledCheckModelNames();
  const currentValue = hiddenInput.value || '';
  const isValid = currentValue === '' || modelNames.includes(currentValue);
  const nextValue = isValid ? currentValue : '';
  hiddenInput.value = nextValue;
  setScheduledCheckModelHint(isValid ? 'channels.scheduledCheckModelHint' : 'channels.scheduledCheckModelFallback');

  const combobox = ensureScheduledCheckModelCombobox();
  const nextLabel = scheduledCheckModelInputValueFromValue(nextValue);
  if (combobox) {
    combobox.setValue(nextValue, nextLabel);
    combobox.refresh();
  } else {
    input.value = nextLabel;
  }

  input.disabled = !checkbox.checked;
  for (const id of ['channelScheduledCheckIntervalMinutes', 'channelScheduledCheckStartTime']) {
    const field = document.getElementById(`${id}Wrapper`);
    if (field) field.hidden = !checkbox.checked;
    const control = document.getElementById(id);
    if (control) {
      control.disabled = !checkbox.checked;
      control.removeAttribute?.('aria-invalid');
    }
    const error = document.getElementById(`${id}Error`);
    if (error) {
      error.hidden = true;
      error.textContent = '';
    }
  }
}

function setChannelWebsocketChecked(checkbox, checked) {
  if (checkbox.checked === checked) return;
  checkbox.checked = checked;
  if (typeof markChannelFormDirty === 'function') {
    markChannelFormDirty();
  }
}

function getEnabledChannelWebsocketURLs() {
  if (typeof getValidInlineURLConfigs !== 'function' || typeof runtimeInlineURL !== 'function') return [];
  const stats = typeof urlStatsMap !== 'undefined' && urlStatsMap ? urlStatsMap : {};
  return getValidInlineURLConfigs()
    .filter(entry => entry.protocols.length === 0 || entry.protocols.includes('codex'))
    .map(runtimeInlineURL)
    .filter(url => url && !stats[url]?.disabled);
}

function getEnabledChannelWebsocketKeys() {
  if (typeof getInlineKeyRows !== 'function') return [];
  const states = typeof currentChannelKeyCooldowns !== 'undefined' ? currentChannelKeyCooldowns : [];
  const disabledIndices = new Set(
    (Array.isArray(states) ? states : [])
      .filter(state => state && state.disabled)
      .map(state => Number(state.key_index))
  );
  return getInlineKeyRows()
    .map((row, index) => ({
      index,
      apiKey: String(row && typeof row === 'object' ? (row.api_key || '') : (row || '')).trim()
    }))
    .filter(item => item.apiKey && !disabledIndices.has(item.index))
    .map(item => item.apiKey);
}

async function detectChannelWebsocketSupport(button) {
  const checkbox = document.getElementById('channelWebsockets');
  if (!checkbox) return false;

  const baseURLs = getEnabledChannelWebsocketURLs();
  if (baseURLs.length === 0) {
    window.showError(window.t('channels.fillApiUrlFirst'));
    return false;
  }
  const codexOAuth = typeof editingChannelAuthType !== 'undefined' && editingChannelAuthType === 'codex_oauth';
  const channelID = typeof editingChannelId !== 'undefined' ? editingChannelId : null;
  if (codexOAuth && !channelID) {
    window.showError(window.t('channels.websocketsProbeSaveOAuthFirst'));
    return false;
  }
  const apiKeys = codexOAuth ? [] : getEnabledChannelWebsocketKeys();
  if (!codexOAuth && apiKeys.length === 0) {
    window.showError(window.t('channels.addAtLeastOneEnabledKey'));
    return false;
  }

  const originalHTML = button?.innerHTML || '';
  if (button) {
    button.disabled = true;
    button.textContent = window.t('channels.websocketsProbing');
  }
  try {
    const customRules = invokeChannelEditorAction('collectCustomRulesForSubmit') || null;
    const proxyURL = (document.getElementById('channelProxyURL')?.value || '').trim();
    let supported = true;
    for (const [index, baseURL] of baseURLs.entries()) {
      const result = await fetchDataWithAuth('/admin/channels/websocket-probe', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          url: baseURL,
          ...(codexOAuth ? { channel_id: channelID } : { api_key: apiKeys[index % apiKeys.length] }),
          proxy_url: proxyURL,
          custom_request_rules: customRules
        })
      });
      if (!result || !result.supported) {
        supported = false;
        break;
      }
    }
    setChannelWebsocketChecked(checkbox, supported);
    window.showNotification(
      window.t(supported ? 'channels.websocketsProbeSupported' : 'channels.websocketsProbeUnsupported'),
      supported ? 'success' : 'warning'
    );
    return supported;
  } catch (error) {
    setChannelWebsocketChecked(checkbox, false);
    const message = window.t('channels.websocketsProbeFailed', { error: error.message });
    window.showError(message);
    return false;
  } finally {
    if (button) {
      button.disabled = false;
      button.innerHTML = originalHTML;
    }
  }
}

async function handleChannelUpdateSuccess({ isNewChannel = false, savedChannelId, response } = {}) {
  if (window.ChannelModalHooks && typeof window.ChannelModalHooks.afterUpdate === 'function') {
    await window.ChannelModalHooks.afterUpdate({
      isNewChannel,
      savedChannelId,
      response
    });
    return;
  }

  if (isNewChannel) {
    channelsCurrentPage = 1;
  }
  if (typeof saveChannelsFilters === 'function') saveChannelsFilters();

  if (typeof reloadChannelsList === 'function') {
    await reloadChannelsList();
  } else if (typeof loadChannels === 'function') {
    await loadChannels();
  }
}

function invokeChannelEditorAction(actionName, ...args) {
  const action = window[actionName];
  if (typeof action === 'function') {
    return action(...args);
  }
  return undefined;
}

/** 管理账户只随 API Key 渠道提交；OAuth 渠道必须完全省略该键，凭据也绝不出现在顶层。 */
function applyChannelManagementPayload(payload) {
  const account = payload.auth_type === 'api_key'
    ? invokeChannelEditorAction('collectManagementAccountForSubmit')
    : null;
  if (account) payload.management_account = account;
  return payload;
}

function initChannelEditorActions() {
  if (typeof window.initDelegatedActions === 'function') {
    window.initDelegatedActions({
      root: document.body,
      boundElement: document.body,
      boundKey: 'channelEditorActionsBound',
      click: {
        'close-channel-modal': () => invokeChannelEditorAction('closeModal'),
        'open-quick-add-channel': (actionTarget) => openQuickAddChannelModal(actionTarget),
        'close-quick-add-channel': () => closeQuickAddChannelModal(),
        'add-inline-url': () => invokeChannelEditorAction('addInlineURL'),
        'batch-delete-urls': () => invokeChannelEditorAction('batchDeleteSelectedURLs'),
        'add-inline-key': () => invokeChannelEditorAction('addInlineKey'),
        'open-key-import-modal': () => invokeChannelEditorAction('openKeyImportModal'),
        'open-key-export-modal': () => invokeChannelEditorAction('openKeyExportModal'),
        'open-key-sort-modal': () => invokeChannelEditorAction('openKeySortModal'),
        'close-key-sort-modal': () => invokeChannelEditorAction('closeKeySortModal'),
        'confirm-key-sort': () => invokeChannelEditorAction('confirmKeySort'),
        'toggle-inline-key-visibility': () => invokeChannelEditorAction('toggleInlineKeyVisibility'),
        'batch-delete-keys': () => invokeChannelEditorAction('batchDeleteSelectedKeys'),
        'add-common-models': (actionTarget) => openCommonModelsModal(actionTarget),
        'close-common-models-modal': () => closeCommonModelsModal(),
        'confirm-common-models': () => confirmCommonModelsSelection(),
        'close-test-modal': () => closeTestModal(),
        'run-channel-test': () => runChannelTest(),
        'run-batch-test': () => runBatchTest(),
        'show-upstream-detail': () => window.UpstreamDetailModal?.show(window._lastTestUpstreamData),
        'toggle-channel-test-response': (actionTarget) => {
          const responseTarget = actionTarget.dataset.responseTarget;
          if (responseTarget) window.toggleResponse(responseTarget);
        },
        'fetch-models-from-api': () => invokeChannelEditorAction('fetchModelsFromAPI'),
        'add-redirect-row': () => invokeChannelEditorAction('addRedirectRow'),
        'export-channel-models': () => invokeChannelEditorAction('exportChannelModels'),
        'open-batch-model-import': () => invokeChannelEditorAction('openBatchModelImportModal'),
        'batch-lowercase-models': () => invokeChannelEditorAction('batchLowercaseSelectedModels'),
        'batch-strip-model-source-prefix': () => invokeChannelEditorAction('batchStripSelectedModelSourcePrefixes'),
        'batch-delete-models': () => invokeChannelEditorAction('batchDeleteSelectedModels'),
        'close-delete-modal': () => invokeChannelEditorAction('closeDeleteModal'),
        'confirm-delete-channel': () => invokeChannelEditorAction('confirmDelete'),
        'close-key-import-modal': () => invokeChannelEditorAction('closeKeyImportModal'),
        'confirm-inline-key-import': () => invokeChannelEditorAction('confirmInlineKeyImport'),
        'close-key-export-modal': () => invokeChannelEditorAction('closeKeyExportModal'),
        'copy-export-keys': () => invokeChannelEditorAction('copyExportKeys'),
        'download-export-keys': () => invokeChannelEditorAction('downloadExportKeys'),
        'close-model-import-modal': () => invokeChannelEditorAction('closeModelImportModal'),
        'confirm-model-import': () => invokeChannelEditorAction('confirmModelImport'),
        'channel-editor-nav': (actionTarget) => revealChannelEditorSection(actionTarget?.dataset?.editorSectionTarget || ''),
        'probe-channel-websocket': (actionTarget) => detectChannelWebsocketSupport(actionTarget),
        'login-channel-management': () => invokeChannelEditorAction('loginManagementAccount'),
        'preview-channel-management-balance': () => invokeChannelEditorAction('previewManagementBalance'),
        'add-custom-rule': (actionTarget) => invokeChannelEditorAction('addCustomRule', actionTarget?.dataset?.customRulesTarget || ''),
        'remove-custom-rule': (actionTarget) => invokeChannelEditorAction('removeCustomRule', actionTarget?.dataset?.customRulesTarget || '', Number(actionTarget?.dataset?.customRulesIndex || '-1')),
        'close-custom-rules-help': () => invokeChannelEditorAction('closeCustomRulesHelp'),
        'add-cooldown-detection-rule': () => invokeChannelEditorAction('addCooldownDetectionRule'),
        'remove-cooldown-detection-rule': (actionTarget) => invokeChannelEditorAction('removeCooldownDetectionRule', Number(actionTarget?.dataset?.cooldownDetectionIndex || '-1')),
        'move-cooldown-detection-rule': (actionTarget) => invokeChannelEditorAction('moveCooldownDetectionRule', Number(actionTarget?.dataset?.cooldownDetectionIndex || '-1'), Number(actionTarget?.dataset?.cooldownDetectionDirection || '0')),
        'test-cooldown-detection-rules': () => invokeChannelEditorAction('testCooldownDetectionRules')
      },
      change: {
        'toggle-select-all-urls': (actionTarget) => invokeChannelEditorAction('toggleSelectAllURLs', actionTarget.checked),
        'toggle-select-all-keys': (actionTarget) => invokeChannelEditorAction('toggleSelectAllKeys', actionTarget.checked),
        'filter-keys-by-status': (actionTarget) => invokeChannelEditorAction('filterKeysByStatus', actionTarget.value),
        'invert-model-selection': () => invokeChannelEditorAction('invertVisibleModelSelection'),
        'switch-model-import-format': (actionTarget) => invokeChannelEditorAction('switchModelImportFormat', actionTarget.value),
        'update-export-preview': () => invokeChannelEditorAction('updateExportPreview')
      },
      input: {
        'filter-models-by-keyword': (actionTarget) => invokeChannelEditorAction('filterModelsByKeyword', actionTarget.value)
      }
    });
  }

  const channelForm = document.getElementById('channelForm');
  if (channelForm && !channelForm.dataset.channelFormBound) {
    channelForm.addEventListener('submit', (event) => {
      return saveChannel(event);
    });
    channelForm.addEventListener('input', () => invokeChannelEditorAction('updateCustomRulesAnyrouterHint'));
    channelForm.addEventListener('input', clearChannelFieldInvalidOnEdit);
    channelForm.dataset.channelFormBound = '1';
  }

  const scheduledCheckCheckbox = document.getElementById('channelScheduledCheckEnabled');
  if (scheduledCheckCheckbox && !scheduledCheckCheckbox.dataset.bound) {
    scheduledCheckCheckbox.addEventListener('change', () => {
      syncScheduledCheckModelState();
    });
    scheduledCheckCheckbox.dataset.bound = '1';
  }

  const enabledCheckbox = document.getElementById('channelEnabled');
  if (enabledCheckbox && !enabledCheckbox.dataset.bound) {
    enabledCheckbox.addEventListener('change', () => {
      renderChannelDrawerStatus(enabledCheckbox.checked);
    });
    enabledCheckbox.dataset.bound = '1';
  }

  initCommonModelsModalEvents();
  initQuickAddChannelModalEvents();
  initModelNormalizationOptions();

  const retryOtherKeysCheckbox = document.getElementById('channelRetryOtherKeysOnFailure');
  if (retryOtherKeysCheckbox && !retryOtherKeysCheckbox.dataset.bound) {
    retryOtherKeysCheckbox.addEventListener('change', () => {
      if (typeof markChannelFormDirty === 'function') {
        markChannelFormDirty();
      }
    });
    retryOtherKeysCheckbox.dataset.bound = '1';
  }
  ensureScheduledCheckModelCombobox();
}

function resetModalKeyStatusFilter() {
  if (typeof currentKeyStatusFilter !== 'undefined') currentKeyStatusFilter = 'all';
  const filter = document.getElementById('keyStatusFilter');
  if (filter) filter.value = 'all';
}

const openCodeChannelPresets = {
  opencode_zen: { name: 'OpenCode-Zen', url: 'https://opencode.ai/zen' },
  opencode_zen_go: { name: 'OpenCode-Zen-Go', url: 'https://opencode.ai/zen/go' }
};

function openOpenCodeChannelDialog() {
  const dialog = document.getElementById('openCodeChannelDialog');
  const form = document.getElementById('openCodeChannelForm');
  const preset = document.getElementById('openCodeChannelPreset');
  if (!dialog || !form || !preset) return;
  if (!dialog.dataset.bound) {
    form.addEventListener('submit', continueOpenCodeChannel);
    dialog.addEventListener('click', (event) => {
      if (event.target === dialog) closeOpenCodeChannelDialog();
    });
    dialog.dataset.bound = '1';
  }
  preset.value = 'opencode_zen';
  if (!dialog.open) dialog.showModal();
}

function closeOpenCodeChannelDialog() {
  const dialog = document.getElementById('openCodeChannelDialog');
  if (dialog?.open) dialog.close();
}

async function continueOpenCodeChannel(event) {
  event.preventDefault();
  const dialog = document.getElementById('openCodeChannelDialog');
  const preset = document.getElementById('openCodeChannelPreset')?.value;
  if (!dialog?.open || !Object.hasOwn(openCodeChannelPresets, preset)) return;
  closeOpenCodeChannelDialog();
  await showAddModal('api_key', preset);
  // 官方模型目录公开，打开即拉取；拉到的模型属于预设初始状态，不算未保存修改。
  await fetchModelsFromAPI({ markDirty: false });
}

/**
 * @brief 决策渠道预设：URL 与 decision-auto 的目标模型，模型前缀决定后端决策协议与端点
 * @details custom 不预填 URL 和目标模型，仍保留 decision-auto 行供用户补全。
 */
const decisionChannelPresets = {
  typesafe: { name: 'TypeSafe', url: 'https://api.typesafe.ai', model: 'jev-1.14.0' },
  gemini: { name: 'Gemini-Decision', url: 'https://generativelanguage.googleapis.com', model: 'gemini-decision-1' },
  openai: { name: 'OpenAI-Decision', url: 'https://api.openai.com', model: 'gpt-6-luna' },
  aliyun: { name: 'Aliyun-Decision', url: 'https://dashscope.aliyuncs.com', model: 'decision-model' },
  vllm_sr: { name: 'vllm-sr', url: 'https://app.vllm-sr.ai', model: 'vllm-sr/d3-ultra' },
  custom: { name: '', url: '', model: '' }
};

/**
 * @brief 打开决策渠道预设对话框，每次打开重置为 TypeSafe 并清空 Key
 */
function openDecisionChannelDialog() {
  const dialog = document.getElementById('decisionChannelDialog');
  const form = document.getElementById('decisionChannelForm');
  if (!dialog.dataset.bound) {
    form.addEventListener('submit', continueDecisionChannel);
    dialog.addEventListener('click', (event) => {
      if (event.target === dialog) closeDecisionChannelDialog();
    });
    dialog.dataset.bound = '1';
  }
  document.getElementById('decisionChannelPreset').value = 'typesafe';
  document.getElementById('decisionChannelKey').value = '';
  if (!dialog.open) dialog.showModal();
}

/**
 * @brief 关闭决策渠道预设对话框，不改动渠道编辑器
 */
function closeDecisionChannelDialog() {
  const dialog = document.getElementById('decisionChannelDialog');
  if (dialog.open) dialog.close();
}

/**
 * @brief 确认决策预设：打开 system_one 渠道编辑器并预填 URL、Key 与 decision-auto 映射
 * @param event 表单提交事件
 * @return 编辑器初始化完成的 Promise；对话框已关闭或预设未知时不做任何事
 * @note 预填内容属于初始状态，不标记为未保存修改。
 */
async function continueDecisionChannel(event) {
  event.preventDefault();
  const dialog = document.getElementById('decisionChannelDialog');
  const presetName = document.getElementById('decisionChannelPreset').value;
  const apiKey = document.getElementById('decisionChannelKey').value.trim();
  if (!dialog.open || !Object.hasOwn(decisionChannelPresets, presetName)) return;
  closeDecisionChannelDialog();
  await showAddModal('system_one', presetName, apiKey);
}

/**
 * @brief 打开新建渠道表单；OAuth 渠道通过登录或导入创建。
 * @param authType 新建入口指定的认证方式，创建后不可改。
 * @param channelPreset 可选的渠道预设名称；system_one 查决策预设，其余查 OpenCode 预设。
 * @param apiKey 可选的首个 API Key。
 * @return 表单初始化完成的 Promise。
 */
async function showAddModal(authType = 'api_key', channelPreset = '', apiKey = '') {
  channelEditorLoadVersion++;
  const preset = (authType === 'system_one' ? decisionChannelPresets : openCodeChannelPresets)[channelPreset];
  copyingChannelId = null;
  editingChannelId = null;
  channelEditorETag = null;
  editingChannelAuthType = authType === 'system_one' ? 'system_one' : 'api_key';
  currentChannelKeyCooldowns = [];
  resetModalKeyStatusFilter();

  setChannelModalTitle(editingChannelAuthType === 'system_one' ? 'channels.addSystemOneChannel' : 'channels.addChannel');
  document.getElementById('channelForm').reset();
  document.getElementById('channelName').value = preset?.name || '';
  document.getElementById('channelEnabled').checked = true;
  document.getElementById('channelScheduledCheckEnabled').checked = false;
  const retryOtherKeysCheckbox = document.getElementById('channelRetryOtherKeysOnFailure');
  if (retryOtherKeysCheckbox) retryOtherKeysCheckbox.checked = false;
  const sameChannelRetriesInput = document.getElementById('channelSameChannelRetries');
  if (sameChannelRetriesInput) sameChannelRetriesInput.value = '0';
  const websocketCheckbox = document.getElementById('channelWebsockets');
  if (websocketCheckbox) websocketCheckbox.checked = false;
  const quotaPassthroughCheckbox = document.getElementById('channelOAuthQuotaPassthrough');
  if (quotaPassthroughCheckbox) quotaPassthroughCheckbox.checked = false;
  document.getElementById('channelScheduledCheckModel').value = '';
  document.getElementById('channelScheduledCheckIntervalMinutes').value = '300';
  document.getElementById('channelScheduledCheckStartTime').value = '00:00';
  setChannelReachabilityFields();
	await ensureProtocolTransformModeCombobox('auto');

  redirectTableData = editingChannelAuthType === 'system_one' && preset ? [{ model: 'decision-auto', redirect_model: preset.model }] : [];
  selectedModelIndices.clear();
  currentModelFilter = '';
  const modelFilterInput = document.getElementById('modelFilterInput');
  if (modelFilterInput) modelFilterInput.value = '';
  renderRedirectTable();
  syncScheduledCheckModelState();

  inlineURLTableData = [emptyInlineURLConfig()];
  if (preset) inlineURLTableData[0].url = preset.url;
  selectedURLIndices.clear();
  urlStatsMap = {};
  renderInlineURLTable();
  clearChannelDuplicateHint();

  inlineKeyTableData = [makeInlineKeyRow(apiKey)];
  inlineKeyVisible = true;
  document.getElementById('inlineEyeIcon').style.display = 'none';
  document.getElementById('inlineEyeOffIcon').style.display = 'block';
  invokeChannelEditorAction('resetManagementAccountDraft', null, getValidInlineURLConfigs(), editingChannelAuthType);
  renderInlineKeyTable();
  if (typeof applyChannelAuthEditorMode === 'function') applyChannelAuthEditorMode(editingChannelAuthType, null);

  invokeChannelEditorAction('resetCustomRulesState', null);
  invokeChannelEditorAction('resetCooldownDetectionState', null);

  resetChannelFormDirty();
  showChannelEditorDrawer();
  scheduleChannelEditorTableSizingSync();
}

/**
 * @brief 从专用编辑接口加载一致的渠道配置与可见凭证。
 * @param id 要编辑的持久化渠道 ID。
 * @param options copy 为 true 时将源配置填入 Loomy 复制草稿，保存时创建新渠道。
 * @return Promise<void>：完成编辑器数据填充或显示加载错误。
 * @throw Error 后续下拉或编辑器依赖初始化失败且未被本函数捕获时。
 * @note 打开并更新编辑弹窗；凭证模式使用公共能力判断。
 */
async function editChannel(id, { copy = false } = {}) {
  const loadVersion = ++channelEditorLoadVersion;
  let editorData;
  try {
    const { payload } = await fetchAPIWithAuthRaw(`/admin/channels/${id}/editor`);
    if (!payload.success) throw new Error(payload.error || window.t('channels.loadChannelsFailed'));
    editorData = payload.data;
  } catch (error) {
    if (loadVersion !== channelEditorLoadVersion) return;
    console.error('Failed to fetch channel editor data', error);
    if (window.showError) window.showError(window.t('channels.loadChannelsFailed'));
    return;
  }
  if (loadVersion !== channelEditorLoadVersion) return;

  const channel = editorData && editorData.channel;
  const apiKeys = editorData && Array.isArray(editorData.keys) ? editorData.keys : null;
  // 版本取自响应体：反向代理压缩时会把 ETag 头弱化为 W/"..."，无法通过强比较。
  const etag = editorData && editorData.version ? `"${editorData.version}"` : null;
  if (!channel || apiKeys === null || (!copy && !etag)) {
    console.error('Incomplete channel editor snapshot');
    if (window.showError) window.showError(window.t('channels.loadChannelsFailed'));
    return;
  }

  const urlStats = editorData.url_stats && Array.isArray(editorData.url_stats.items)
    ? editorData.url_stats.items
    : [];

  await ensureProtocolTransformModeCombobox(channel.protocol_transform_mode);
  if (loadVersion !== channelEditorLoadVersion) return;

  resetModalKeyStatusFilter();
  editingChannelId = copy ? null : id;
  channelEditorETag = copy ? null : etag;
  copyingChannelId = copy ? id : null;
  editingChannelAuthType = channel.auth_type === 'system_one' || isCredentialChannelAuthType(channel.auth_type)
    ? channel.auth_type
    : 'api_key';
  clearChannelDuplicateHint();

  setChannelModalTitle(copy ? 'channels.copyChannel' : 'channels.editChannel');
  if (!copy) renderChannelDrawerIdentity(channel);
  document.getElementById('channelName').value = copy ? generateCopyName(channel.name) : channel.name;
  setInlineURLTableData(channel.urls);
  applyURLStats(urlStats);

  const now = Date.now();
  currentChannelKeyCooldowns = apiKeys.map((apiKey, index) => {
    const cooldownUntilMs = (apiKey.cooldown_until || 0) * 1000;
    const remainingMs = Math.max(0, cooldownUntilMs - now);
    return {
      key_index: Number.isInteger(apiKey.key_index) ? apiKey.key_index : index,
      cooldown_remaining_ms: remainingMs,
      disabled: Boolean(apiKey.disabled)
    };
  });

  setInlineKeyTableDataFromAPI(apiKeys);
  if (inlineKeyTableData.length === 1 && !inlineKeyTableData[0].api_key) {
    currentChannelKeyCooldowns = [];
  }

  inlineKeyVisible = true;
  document.getElementById('inlineEyeIcon').style.display = 'none';
  document.getElementById('inlineEyeOffIcon').style.display = 'block';
  invokeChannelEditorAction(
    'resetManagementAccountDraft',
    editorData.management_account || null,
    channel.urls || [],
    editingChannelAuthType
  );
  renderInlineKeyTable();
  if (typeof applyChannelAuthEditorMode === 'function') {
    applyChannelAuthEditorMode(
      editingChannelAuthType,
      editorData.oauth_credential || null,
      copy ? { ...channel, id: null } : channel,
      editorData.oauth_credential_info || null
    );
  }
  document.getElementById('channelPriority').value = channel.priority;
  document.getElementById('channelWeight').value = channel.weight > 0 ? String(channel.weight) : '';
  document.getElementById('channelRPMLimit').value = channel.rpm_limit || 0;
  document.getElementById('channelMaxConcurrency').value = String(channel.max_concurrency || 0);
  document.getElementById('channelDailyCostLimit').value = channel.daily_cost_limit || 0;
  document.getElementById('channelEnabled').checked = copy || channel.enabled;
  const websocketCheckbox = document.getElementById('channelWebsockets');
  if (websocketCheckbox) websocketCheckbox.checked = !!channel.websockets;
  const quotaPassthroughCheckbox = document.getElementById('channelOAuthQuotaPassthrough');
  if (quotaPassthroughCheckbox) quotaPassthroughCheckbox.checked = channel.oauth_quota_passthrough === true;
  document.getElementById('channelScheduledCheckEnabled').checked = !!channel.scheduled_check_enabled;
  document.getElementById('channelScheduledCheckModel').value = channel.scheduled_check_model || '';
  document.getElementById('channelScheduledCheckIntervalMinutes').value = channel.scheduled_check_interval_minutes ?? 300;
  document.getElementById('channelScheduledCheckStartTime').value = channel.scheduled_check_start_time ?? '00:00';
  setChannelReachabilityFields(channel);
  const retryOtherKeysCheckbox = document.getElementById('channelRetryOtherKeysOnFailure');
  if (retryOtherKeysCheckbox) retryOtherKeysCheckbox.checked = !!channel.retry_other_keys_on_failure;
  const sameChannelRetriesInput = document.getElementById('channelSameChannelRetries');
  if (sameChannelRetriesInput) sameChannelRetriesInput.value = String(channel.same_channel_retries || 0);

  // 加载模型配置（新格式：models是 {model, redirect_model} 数组）
  const modelCooldowns = new Map(
    (channel.model_cooldowns || []).map(cooldown => [cooldown.model, cooldown])
  );
  const configuredModels = channel.models || [];
  const targets = modelCooldowns.size ? indexEditorModelTargets(configuredModels) : null;
  redirectTableData = configuredModels.map(m => {
    const modelName = m.model || '';
    const redirectModel = m.redirect_model || '';
    const cooldown = targets && modelCooldowns.get(resolveEditorActualModel(configuredModels, m, targets));
    return {
      model: modelName,
      redirect_model: redirectModel,
      disabled: !!m.disabled,
      ...rowPricingField(m.pricing),
      cooldown_until: cooldown?.cooldown_until || '',
      cooldown_remaining_ms: cooldown?.cooldown_remaining_ms || 0
    };
  });
  selectedModelIndices.clear();
  currentModelFilter = '';
  const modelFilterInput = document.getElementById('modelFilterInput');
  if (modelFilterInput) modelFilterInput.value = '';
  renderRedirectTable();

  invokeChannelEditorAction('resetCustomRulesState', channel.custom_request_rules || null);
  invokeChannelEditorAction('resetCooldownDetectionState', channel.cooldown_detection_rules || null);

  const proxyUrlInput = document.getElementById('channelProxyURL');
  if (proxyUrlInput) proxyUrlInput.value = channel.proxy_url || '';
  const availableTimeStart = document.getElementById('channelAvailableTimeStart');
  const availableTimeEnd = document.getElementById('channelAvailableTimeEnd');
  if (availableTimeStart) availableTimeStart.value = channel.available_time_start || '';
  if (availableTimeEnd) availableTimeEnd.value = channel.available_time_end || '';

  resetChannelFormDirty();
  showChannelEditorDrawer(copy ? null : channel);
  scheduleChannelEditorTableSizingSync();
}

// 抽屉每次打开或关闭都递增；异步结果据此丢弃已离开的编辑会话。
let channelEditorSession = 0;
// 加载阶段独立计数，读取失败不会使当前显示的表单会话失效。
let channelEditorLoadVersion = 0;

/**
 * @brief 打开渠道编辑器，初始化高级设置草稿和定时签到提示。
 * @param channel 正在编辑的渠道快照，新建或复制时为 null。
 */
function showChannelEditorDrawer(channel = null) {
  channelEditorSession++;
  setChannelSavePending(false);
  const qoderHint = document.getElementById('channelQoderScheduledCheckinHint');
  if (qoderHint) qoderHint.hidden = channel?.auth_type !== 'qoder_oauth';
  const codeBuddyHint = document.getElementById('channelCodeBuddyScheduledCheckinHint');
  if (codeBuddyHint) codeBuddyHint.hidden = !(channel?.auth_type === 'codebuddy_oauth' && !channel.codebuddy_enterprise && channel.id);
  invokeChannelEditorAction('beginAdvancedSettingsDraft');
  document.getElementById('channelModal').classList.add('show');
  const main = document.getElementById('channelEditorMain');
  if (!main) return;
  delete main.dataset.navScrollTop;
  main.scrollTop = 0;
  bindChannelEditorScrollSpy(main);
  setActiveChannelEditorNav('basic');
}

function channelEditorSections(main) {
  return Array.from(main.querySelectorAll('[data-editor-section]'))
    .filter(section => !section.hidden);
}

function setActiveChannelEditorNav(sectionName) {
  const nav = document.getElementById('channelEditorNav');
  if (!nav) return;
  nav.querySelectorAll('[data-editor-section-target]').forEach((item) => {
    if (item.dataset.editorSectionTarget === sectionName) {
      item.setAttribute('aria-current', 'true');
    } else {
      item.removeAttribute('aria-current');
    }
  });
}

function revealChannelEditorSection(sectionName) {
  const main = document.getElementById('channelEditorMain');
  const section = main?.querySelector(`[data-editor-section="${sectionName}"]`);
  if (!section || section.hidden) return;
  section.scrollIntoView({ block: 'start' });
  // 底部的短分区无法滚到顶端；在用户继续滚动前保留点击的导航项。
  main.dataset.navScrollTop = String(main.scrollTop);
  setActiveChannelEditorNav(sectionName);
}

// 滚动时高亮最后一个顶部越过视口上沿的分区；滚到底时高亮最后一个分区。
function bindChannelEditorScrollSpy(main) {
  if (!main || main.dataset.scrollSpyBound === '1') return;
  main.dataset.scrollSpyBound = '1';
  let frame = 0;
  main.addEventListener('scroll', () => {
    if (frame) return;
    frame = requestAnimationFrame(() => {
      frame = 0;
      if (main.dataset.navScrollTop === String(main.scrollTop)) return;
      delete main.dataset.navScrollTop;
      const sections = channelEditorSections(main);
      if (sections.length === 0) return;
      const atBottom = main.scrollTop + main.clientHeight >= main.scrollHeight - 2;
      const threshold = main.getBoundingClientRect().top + 24;
      let current = sections[0];
      for (const section of sections) {
        if (section.getBoundingClientRect().top <= threshold) current = section;
      }
      if (atBottom) current = sections[sections.length - 1];
      setActiveChannelEditorNav(current.dataset.editorSection);
    });
  }, { passive: true });
}

/**
 * @brief 关闭渠道编辑窗口，有未保存修改时先确认。
 * @return 关闭或取消关闭后完成的 Promise。
 * @note 无未保存修改时同步关闭；关闭会使旧编辑会话失效。
 */
async function closeModal() {
  if (channelFormDirty && !await window.showConfirm({ message: window.t('channels.unsavedChanges'), danger: true })) {
    return;
  }
  channelEditorSession++;
  channelEditorLoadVersion++;
  document.getElementById('channelModal').classList.remove('show');
  clearChannelRequiredFieldMarks();
  invokeChannelEditorAction('discardAdvancedSettingsDraft');
  invokeChannelEditorAction('clearManagementBalancePreview');
  editingChannelId = null;
  channelEditorETag = null;
  copyingChannelId = null;
  clearChannelDuplicateHint();
  resetChannelFormDirty();
}

let channelDuplicateHintTimer = null;
let channelDuplicateHintRequestSeq = 0;

async function checkChannelDuplicate(urls, options = {}) {
  try {
    const resp = await fetchAPIWithAuth('/admin/channels/check-duplicate', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ urls })
    });
    if (!resp.success) return [];
    return Array.isArray(resp.data?.duplicates) ? resp.data.duplicates : [];
  } catch (e) {
    if (!options.silent) {
      console.warn('渠道重复检测失败，已放行:', e);
    }
    return [];
  }
}

function clearChannelDuplicateHint() {
  channelDuplicateHintRequestSeq++;
  const hint = document.getElementById('channelDuplicateHint');
  if (!hint) return;
  hint.hidden = true;
  hint.textContent = '';
}

function renderChannelDuplicateHint(dupes) {
  const hint = document.getElementById('channelDuplicateHint');
  if (!hint) return;

  const names = dupes
    .map(d => (d && d.name ? d.name.trim() : ''))
    .filter(Boolean);
  if (names.length === 0) {
    clearChannelDuplicateHint();
    return;
  }

  const visibleNames = names.slice(0, 3);
  const separator = window.t('channels.duplicateChannelHintSeparator');
  const extraCount = names.length - visibleNames.length;
  const extra = extraCount > 0
    ? window.t('channels.duplicateChannelHintMore', { count: extraCount })
    : '';

  hint.textContent = window.t('channels.duplicateChannelHint', {
    list: visibleNames.join(separator),
    extra
  });
  hint.hidden = false;
}

async function refreshChannelDuplicateHint() {
  if (!document.getElementById('channelDuplicateHint')) return;

  if (editingChannelId) {
    clearChannelDuplicateHint();
    return;
  }

  const validURLConfigs = typeof getValidInlineURLConfigs === 'function' ? getValidInlineURLConfigs() : [];
  if (validURLConfigs.length === 0) {
    clearChannelDuplicateHint();
    return;
  }

  const requestSeq = ++channelDuplicateHintRequestSeq;
  const dupes = await checkChannelDuplicate(validURLConfigs, { silent: true });
  if (requestSeq !== channelDuplicateHintRequestSeq) return;
  if (dupes.length > 0) {
    renderChannelDuplicateHint(dupes);
  } else {
    clearChannelDuplicateHint();
  }
}

function scheduleChannelDuplicateHintCheck() {
  channelDuplicateHintRequestSeq++;
  if (channelDuplicateHintTimer && typeof clearTimeout === 'function') {
    clearTimeout(channelDuplicateHintTimer);
  }
  channelDuplicateHintTimer = null;

  const hint = document.getElementById('channelDuplicateHint');
  if (!hint) return;
  hint.hidden = true;
  hint.textContent = '';

  if (editingChannelId) {
    clearChannelDuplicateHint();
    return;
  }

  const validURLConfigs = typeof getValidInlineURLConfigs === 'function' ? getValidInlineURLConfigs() : [];
  if (validURLConfigs.length === 0) {
    clearChannelDuplicateHint();
    return;
  }

  const run = () => {
    channelDuplicateHintTimer = null;
    return refreshChannelDuplicateHint();
  };
  if (typeof setTimeout === 'function') {
    channelDuplicateHintTimer = setTimeout(run, 350);
  } else {
    run();
  }
}

function confirmDuplicateChannel(dupes) {
  const list = dupes.map(d => {
    const urls = (Array.isArray(d.urls) ? d.urls : [])
      .map(runtimeInlineURL)
      .filter(Boolean);
    return `• ${d.name}\n  ${urls.join('\n  ')}`;
  }).join('\n\n');
  return window.showConfirm(window.t('channels.duplicateChannelFound', { list }));
}

function setChannelSavePending(pending) {
  const saveBtn = document.getElementById('channelSaveBtn');
  if (!saveBtn) return;
  saveBtn.disabled = Boolean(pending);
}

function normalizeRowPricing(pricing) {
  const api = typeof window !== 'undefined' ? window.ChannelModelPricing : undefined;
  if (api) return api.normalizeChannelModelPricing(pricing);
  // 价格脚本未加载时原样保留，避免保存渠道时静默丢掉已配置的价格；后端负责校验。
  return pricing && typeof pricing === 'object' ? pricing : null;
}

// 仅在配置了渠道价格时携带 pricing 键，未配置的行保持原有形状。
function rowPricingField(pricing) {
  const normalized = normalizeRowPricing(pricing);
  return normalized ? { pricing: normalized } : {};
}

function collectModelsForSubmit(rows) {
  return (rows || [])
    .filter(r => r.model && r.model.trim())
    .map(r => {
      const entry = {
        model: r.model.trim(),
        redirect_model: (r.redirect_model || '').trim(),
        disabled: !!r.disabled
      };
      const pricing = normalizeRowPricing(r.pricing);
      if (pricing) entry.pricing = pricing;
      return entry;
    });
}

function validateChannelScheduledCheckSchedule() {
  const intervalInput = document.getElementById('channelScheduledCheckIntervalMinutes');
  const startInput = document.getElementById('channelScheduledCheckStartTime');
  const interval = Number(intervalInput.value);
  const scheduleErrors = [
    [intervalInput, Number.isInteger(interval) && interval >= 1 && interval <= 1440, 'channels.scheduledCheckIntervalInvalid'],
    [startInput, /^(?:[01]\d|2[0-3]):[0-5]\d$/.test(startInput.value.trim()), 'channels.scheduledCheckStartInvalid']
  ];
  for (const [input, valid, errorKey] of scheduleErrors) {
    const error = document.getElementById(`${input.id}Error`);
    if (error) {
      error.textContent = valid ? '' : window.t(errorKey);
      error.hidden = valid;
    }
    if (!valid) {
      revealChannelEditorSection('schedule');
      input.setAttribute('aria-invalid', 'true');
      input.focus();
      return false;
    }
    input.removeAttribute?.('aria-invalid');
  }
  return true;
}

/**
 * @brief 回填当前渠道的连通性检测设置，旧渠道采用新建默认值。
 * @param channel 编辑或复制时的源渠道，新建时为空。
 */
function setChannelReachabilityFields(channel) {
  const supported = editingChannelAuthType === 'api_key';
  document.getElementById('channelReachabilityGroup').hidden = !supported;
  document.getElementById('channelReachabilityHelp').hidden = !supported;
  document.getElementById('channelReachabilityEnabled').checked = supported && channel?.reachability_enabled === true;
  const interval = document.getElementById('channelReachabilityIntervalMinutes');
  interval.disabled = !supported;
  interval.value = channel?.reachability_interval_minutes ?? 15;
  interval.removeAttribute('aria-invalid');
  document.getElementById('channelReachabilityIntervalMinutesError').hidden = true;
}

/**
 * @brief 读取并校验 API Key 渠道的连通性检测字段。
 * @return 保存字段对象。其他认证类型省略字段，校验失败时返回 null 并显示错误。
 */
function collectChannelReachabilitySettings() {
  if (editingChannelAuthType !== 'api_key') return {};

  const interval = document.getElementById('channelReachabilityIntervalMinutes');
  const minutes = Number(interval.value);
  const valid = Number.isInteger(minutes) && minutes >= 1 && minutes <= 1440;
  const error = document.getElementById('channelReachabilityIntervalMinutesError');
  error.hidden = valid;
  if (!valid) {
    error.textContent = window.t('channels.scheduledCheckIntervalInvalid');
    revealChannelEditorSection('schedule');
    interval.setAttribute('aria-invalid', 'true');
    interval.focus();
    return null;
  }
  interval.removeAttribute('aria-invalid');
  return {
    reachability_enabled: document.getElementById('channelReachabilityEnabled').checked,
    reachability_interval_minutes: minutes
  };
}

// 必填项按编辑器分区顺序排列；标签复用分区可见文案（去掉末尾的必填星号）
const CHANNEL_REQUIRED_FIELDS = [
  { field: 'name', section: 'basic', labelKey: 'channels.channelName', element: () => document.getElementById('channelName') },
  { field: 'urls', section: 'urls', labelKey: 'channels.apiUrl', element: () => document.querySelector('.channel-editor-group--urls') },
  { field: 'keys', section: 'keys', labelKey: 'channels.apiKey', element: () => document.getElementById('channelKeyEditorGroup') },
  { field: 'models', section: 'models', labelKey: 'channels.modelConfig', element: () => document.querySelector('.channel-editor-group--models') }
];

function setChannelFieldInvalid(element, invalid) {
  if (!element) return;
  if (invalid) {
    element.classList.add('is-invalid');
    if (element.tagName === 'INPUT') element.setAttribute('aria-invalid', 'true');
    return;
  }
  element.classList.remove('is-invalid');
  element.removeAttribute('aria-invalid');
  element.querySelectorAll?.('[aria-invalid]').forEach(node => node.removeAttribute('aria-invalid'));
}

function clearChannelRequiredFieldMarks() {
  CHANNEL_REQUIRED_FIELDS.forEach(({ element }) => setChannelFieldInvalid(element(), false));
}

// 表格类必填项聚焦首个可编辑单元格，空表时聚焦分区的添加按钮
function channelRequiredFieldFocusTarget(element) {
  if (!element || element.tagName === 'INPUT') return element;
  const target = element.querySelector('tbody input:not([type="checkbox"]), .channel-editor-section-actions button');
  if (target?.tagName === 'INPUT') target.setAttribute('aria-invalid', 'true');
  return target || element;
}

function clearChannelFieldInvalidOnEdit(event) {
  const marked = event.target?.closest?.('.is-invalid');
  if (marked) setChannelFieldInvalid(marked, false);
}

function validateChannelRequiredFields(missingByField) {
  clearChannelRequiredFieldMarks();
  const missing = CHANNEL_REQUIRED_FIELDS.filter(({ field }) => missingByField[field]);
  if (missing.length === 0) return true;

  missing.forEach(({ element }) => setChannelFieldInvalid(element(), true));
  const [first] = missing;
  revealChannelEditorSection(first.section);
  channelRequiredFieldFocusTarget(first.element())?.focus?.();
  const fields = missing
    .map(({ labelKey }) => String(window.t(labelKey)).replace(/\s*\*\s*$/, ''))
    .join(window.t('channels.requiredFieldSeparator'));
  window.showError(window.t('channels.fillAllRequired', { fields }));
  return false;
}

/**
 * @brief 判断渠道或 Key 权重是否合法
 * @param value 已转为数字的权重
 * @return 0..10000 的整数返回 true；0 表示自动权重
 */
function isValidRoutingWeight(value) {
  return Number.isInteger(value) && value >= 0 && value <= 10000;
}

/**
 * @brief 校验编辑器并创建或更新渠道。
 * @param event 可选的表单提交事件，用于阻止默认提交。
 * @return Promise<void>：保存及列表刷新完成，或已反馈校验与接口错误。
 * @note 写入渠道并刷新页面；凭证渠道不得将展示用掩码 Key 回传为真实凭证。
 */
async function saveChannel(event) {
  event.preventDefault();
  const channelId = editingChannelId;
  const etag = channelEditorETag;
  if (channelId && !etag) {
    if (window.showError) window.showError(window.t('channels.editorSaveConflict'));
    return;
  }
  if (!validateChannelScheduledCheckSchedule()) return;
  const reachability = collectChannelReachabilitySettings();
  if (!reachability) return;
  if (invokeChannelEditorAction('commitAdvancedSettingsDraft') === false) return;

  const cooldownRuleErrors = invokeChannelEditorAction('validateCooldownDetectionRulesForSubmit');
  if (Array.isArray(cooldownRuleErrors) && cooldownRuleErrors.length > 0) {
    const message = `${window.t('channels.cooldownDetection.saveIncomplete', 'Cannot save channel: complete all cooldown detection rules.')} ${cooldownRuleErrors.join(' · ')}`;
    window.showError(message);
    return;
  }

  const validURLConfigs = getValidInlineURLConfigs();
  const isOAuth = isCredentialChannelAuthType(editingChannelAuthType);
  const validKeyRows = isOAuth ? [] : getValidInlineKeyRows();
  if (validKeyRows.some(row => !Number.isInteger(row.priority) || row.priority < -99999 || row.priority > 9999999)) {
    if (window.showError) window.showError(window.t('channels.keyPriorityInvalid'));
    return;
  }
  if (validKeyRows.some(row => !isValidRoutingWeight(row.weight))) {
    if (window.showError) window.showError(window.t('channels.keyWeightInvalid'));
    return;
  }
  const weightRaw = document.getElementById('channelWeight').value.trim();
  const channelWeight = weightRaw === '' ? 0 : Number(weightRaw);
  if (!isValidRoutingWeight(channelWeight)) {
    if (window.showError) window.showError(window.t('channels.weightInvalid'));
    return;
  }
  const validKeys = validKeyRows.map(row => row.api_key);

  document.getElementById('channelApiKey').value = validKeys.join(',');

  // 构建模型配置（新格式：models 数组）
  const models = collectModelsForSubmit(redirectTableData);


  const quotaPassthroughCheckbox = document.getElementById('channelOAuthQuotaPassthrough');
  const formData = {
    name: document.getElementById('channelName').value.trim(),
    auth_type: editingChannelAuthType,
    urls: validURLConfigs,
    api_key: validKeys.join(','),
    api_keys: validKeyRows.map(row => ({
      api_key: row.api_key,
      note: row.note || '',
      allowed_models: Array.isArray(row.allowed_models) ? [...row.allowed_models] : [],
      detected_models: Array.isArray(row.detected_models) ? [...row.detected_models] : [],
      model_scope_empty: row.model_scope_empty === true,
      model_scope_auto: row.model_scope_auto === true,
      cost_multiplier: row.cost_multiplier,
      priority: row.priority,
      weight: row.weight
    })),
    protocol_transform_mode: getProtocolTransformMode(),
    priority: parseInt(document.getElementById('channelPriority').value) || 0,
    weight: channelWeight,
    rpm_limit: parseInt(document.getElementById('channelRPMLimit').value) || 0,
    max_concurrency: parseInt(document.getElementById('channelMaxConcurrency').value) || 0,
    daily_cost_limit: parseFloat(document.getElementById('channelDailyCostLimit').value) || 0,
    models: models,
    enabled: document.getElementById('channelEnabled').checked,
    scheduled_check_enabled: document.getElementById('channelScheduledCheckEnabled').checked,
    websockets: !!document.getElementById('channelWebsockets')?.checked,
    oauth_quota_passthrough: !!quotaPassthroughCheckbox && !quotaPassthroughCheckbox.disabled && quotaPassthroughCheckbox.checked,
    scheduled_check_model: document.getElementById('channelScheduledCheckModel').value.trim(),
    scheduled_check_interval_minutes: Number(document.getElementById('channelScheduledCheckIntervalMinutes').value),
    scheduled_check_start_time: document.getElementById('channelScheduledCheckStartTime').value.trim(),
    ...reachability,
    custom_request_rules: invokeChannelEditorAction('collectCustomRulesForSubmit') || null,
    cooldown_detection_rules: invokeChannelEditorAction('collectCooldownDetectionRulesForSubmit') || null,
    proxy_url: (document.getElementById('channelProxyURL')?.value || '').trim(),
    available_time_start: (document.getElementById('channelAvailableTimeStart')?.value || '').trim(),
    available_time_end: (document.getElementById('channelAvailableTimeEnd')?.value || '').trim(),
    retry_other_keys_on_failure: !!document.getElementById('channelRetryOtherKeysOnFailure')?.checked,
    same_channel_retries: parseInt(document.getElementById('channelSameChannelRetries')?.value, 10) || 0
  };
  if (isOAuth) {
    // OAuth 凭证 1:1：倍率经合成 Key 行提交（后端 ToConfig 取 APIKeys[0].CostMultiplier 写入渠道列）。
    // 合成行的 api_key 为掩码后的非空值，保证不被 normalizeAPIKeys 丢弃；未提交时后端保底现值。
    const synthetic = inlineKeyTableData && inlineKeyTableData.length > 0
      ? normalizeInlineKeyRow(inlineKeyTableData[0])
      : null;
    if (synthetic && synthetic.api_key) {
      formData.api_keys = [{ api_key: synthetic.api_key, cost_multiplier: synthetic.cost_multiplier }];
    }
  }
  applyChannelManagementPayload(formData);

  if (!validateChannelRequiredFields({
    name: !formData.name,
    urls: formData.urls.length === 0,
    keys: !isOAuth && !formData.api_key,
    // ZAI 已授权账号可能尚无套餐模型，仍需允许编辑名称、代理等配置。
    models: formData.models.length === 0 && editingChannelAuthType !== 'zai_oauth'
  })) return;

  const session = channelEditorSession;
  const copySourceID = copyingChannelId;
  setChannelSavePending(true);
  try {
    if (!channelId && !copySourceID) {
      const dupes = await checkChannelDuplicate(validURLConfigs);
      if (dupes.length > 0 && !await confirmDuplicateChannel(dupes)) return;
      if (session !== channelEditorSession) return;
    }

    const headers = { 'Content-Type': 'application/json' };
    const body = JSON.stringify(formData);
    let resp;
    if (channelId) {
      const { res, payload } = await fetchAPIWithAuthRaw(`/admin/channels/${channelId}`, {
        method: 'PUT', headers: { ...headers, 'If-Match': etag }, body
      });
      if (session !== channelEditorSession) return;
      if (res.status === 412) {
        channelEditorETag = null;
        markChannelFormDirty();
        if (window.showError) window.showError(window.t('channels.editorSaveConflict'));
        return;
      }
      resp = payload;
    } else {
      const url = copySourceID ? `/admin/channels/${copySourceID}/loomy-copy` : '/admin/channels';
      resp = await fetchAPIWithAuth(url, { method: 'POST', headers, body });
      if (session !== channelEditorSession) return;
    }

    if (!resp.success) throw new Error(resp.error || window.t('channels.msg.saveFailed'));

    const isNewChannel = !channelId;

    invokeChannelEditorAction('completeManagementAccountSave');
    resetChannelFormDirty(); // 保存成功，重置dirty状态（避免closeModal弹确认框）
    setChannelSavePending(false);
    closeModal();
    await handleChannelUpdateSuccess({ isNewChannel, savedChannelId: channelId, response: resp });
    if (window.showSuccess) window.showSuccess(isNewChannel ? window.t('channels.channelAdded') : window.t('channels.channelUpdated'));
  } catch (e) {
    console.error('Save channel failed', e);
    if (window.showError) window.showError(window.t('channels.saveFailed', { error: e.message }));
  } finally {
    if (session === channelEditorSession) setChannelSavePending(false);
  }
}

function deleteChannel(id, name) {
  deletingChannelRequest = {
    type: 'single',
    channelIDs: [id],
    url: `/admin/channels/${id}`,
    options: {
      method: 'DELETE'
    }
  };
  const messageEl = document.getElementById('deleteModalMessage');
  if (messageEl) {
    messageEl.textContent = window.t('channels.confirmDeleteNamed', { name });
  }
  document.getElementById('deleteModal').classList.add('show');
}

function closeDeleteModal() {
  document.getElementById('deleteModal').classList.remove('show');
  deletingChannelRequest = null;
}

async function confirmDelete() {
  if (!deletingChannelRequest) return;

  try {
    const { channelIDs, options, type, url } = deletingChannelRequest;
    const resp = await fetchAPIWithAuth(url, options);

    if (!resp.success) throw new Error(resp.error || window.t('common.failed'));

    closeDeleteModal();
    channelIDs.forEach((channelID) => {
      selectedChannelIds.delete(normalizeSelectedChannelID(channelID));
    });
    if (type === 'single') {
      channelsCurrentPage = 1;
    }
    if (typeof saveChannelsFilters === 'function') saveChannelsFilters();
    await reloadChannelsList();
    if (window.showSuccess) {
      if (type === 'batch') {
        const data = resp.data || {};
        window.showSuccess(window.t('channels.batchDeleteSummary', {
          deleted: data.deleted || 0,
          notFound: data.not_found_count || 0
        }));
      } else {
        window.showSuccess(window.t('channels.channelDeleted'));
      }
    }
  } catch (e) {
    console.error('Delete channel failed', e);
    if (window.showError) {
      const errorKey = deletingChannelRequest && deletingChannelRequest.type === 'batch'
        ? 'channels.batchOperationFailed'
        : 'channels.saveFailed';
      window.showError(window.t(errorKey, { error: e.message }));
    }
  }
}

function setLocalChannelEnabled(id, enabled) {
  const channelId = Number(id);
  const previous = [];
  const seenState = new Set();
  const removedEntries = [];
  const shouldRemoveFromCurrentList = !channelEnabledMatchesCurrentStatus(enabled);
  const previousTotalCount = typeof channelsTotalCount !== 'undefined' ? channelsTotalCount : null;
  let removedFromChannels = false;

  const updateList = (list) => {
    if (!Array.isArray(list)) return;
    for (let index = list.length - 1; index >= 0; index--) {
      const channel = list[index];
      if (Number(channel && channel.id) !== channelId) continue;
      if (!seenState.has(channel)) {
        seenState.add(channel);
        previous.push({ channel, enabled: channel.enabled });
      }
      channel.enabled = enabled;
      if (shouldRemoveFromCurrentList) {
        removedEntries.push({ list, index, channel });
        if (typeof channels !== 'undefined' && list === channels) {
          removedFromChannels = true;
        }
        list.splice(index, 1);
      }
    }
  };

  if (typeof channels !== 'undefined') updateList(channels);
  if (typeof filteredChannels !== 'undefined') updateList(filteredChannels);
  syncLocalChannelPaginationAfterEnabledChange(removedFromChannels ? -1 : 0);

  return () => {
    previous.forEach((entry) => {
      entry.channel.enabled = entry.enabled;
    });
    removedEntries.slice().reverse().forEach((entry) => {
      if (entry.list.includes(entry.channel)) return;
      entry.list.splice(Math.min(entry.index, entry.list.length), 0, entry.channel);
    });
    if (previousTotalCount !== null) {
      channelsTotalCount = previousTotalCount;
      if (typeof channelsPageSize !== 'undefined') {
        channelsTotalPages = Math.max(1, Math.ceil(channelsTotalCount / channelsPageSize));
      }
    }
  };
}

function channelEnabledMatchesCurrentStatus(enabled) {
  if (typeof filters === 'undefined' || !filters || !filters.status || filters.status === 'all') {
    return true;
  }
  if (filters.status === 'enabled') return enabled === true;
  if (filters.status === 'disabled') return enabled === false;
  return true;
}

function syncLocalChannelPaginationAfterEnabledChange(delta) {
  if (!delta || typeof channelsTotalCount === 'undefined') return;
  channelsTotalCount = Math.max(0, channelsTotalCount + delta);
  if (typeof channelsPageSize !== 'undefined') {
    channelsTotalPages = Math.max(1, Math.ceil(channelsTotalCount / channelsPageSize));
    if (typeof channelsCurrentPage !== 'undefined' && channelsCurrentPage > channelsTotalPages) {
      channelsCurrentPage = channelsTotalPages;
    }
  }
}

function renderLocalChannelsAfterEnabledChange() {
  if (typeof filterChannels === 'function') {
    filterChannels();
  } else if (typeof renderChannels === 'function') {
    renderChannels();
  }
  if (typeof updateChannelsPagination === 'function') {
    updateChannelsPagination();
  }
}

async function toggleChannel(id, enabled) {
  const rollbackLocalChange = setLocalChannelEnabled(id, enabled);
  renderLocalChannelsAfterEnabledChange();

  try {
    const resp = await fetchAPIWithAuth(`/admin/channels/${id}`, {
      method: 'PUT',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ enabled })
    });
    if (!resp.success) throw new Error(resp.error || window.t('common.failed'));
    if (window.showSuccess) window.showSuccess(enabled ? window.t('channels.channelEnabled') : window.t('channels.channelDisabled'));
  } catch (e) {
    rollbackLocalChange();
    renderLocalChannelsAfterEnabledChange();
    console.error('Toggle failed', e);
    if (window.showError) window.showError(window.t('common.failed'));
  }
}

function syncSelectedChannelsWithLoadedChannels() {
  const loadedIDs = new Set((channels || [])
    .map(ch => normalizeSelectedChannelID(ch.id))
    .filter(Boolean));
  let changed = false;
  selectedChannelIds.forEach((id) => {
    if (!loadedIDs.has(id)) {
      selectedChannelIds.delete(id);
      changed = true;
    }
  });
  if (changed) {
    updateBatchChannelSelectionUI();
  }
}

function getSelectedChannelIDs() {
  return Array.from(selectedChannelIds)
    .map(id => Number(id))
    .filter(id => Number.isFinite(id) && id > 0);
}

function getVisibleChannelsForSelection() {
  return Array.isArray(filteredChannels) ? filteredChannels : (channels || []);
}

function renderBatchSummary(selectedCount) {
  const marker = '__count_marker__';
  const raw = String(window.t('channels.batchSelectedCount', { count: marker }));
  const text = raw.includes(marker)
    ? raw.replace(marker, '')
    : String(window.t('channels.batchSelectedCount', { count: selectedCount }));
  const compact = text.replace(/\s+/g, ' ').trim();
  if (/[\u4e00-\u9fff]/.test(compact)) {
    return compact.replace(/\s+/g, '');
  }
  return compact;
}

function updateBatchChannelSelectionUI() {
  const selectedCount = getSelectedChannelIDs().length;
  const visibleChannels = getVisibleChannelsForSelection();
  const visibleCount = visibleChannels.length;
  let visibleSelectedCount = 0;
  visibleChannels.forEach((ch) => {
    if (selectedChannelIds.has(normalizeSelectedChannelID(ch.id))) {
      visibleSelectedCount++;
    }
  });

  const floatingMenu = document.getElementById('batchFloatingMenu');
  const batchBusy = floatingMenu?.getAttribute?.('aria-busy') === 'true';
  if (floatingMenu) {
    const visible = selectedCount > 0;
    floatingMenu.classList.toggle('is-visible', visible);
    floatingMenu.setAttribute('aria-hidden', visible ? 'false' : 'true');
    floatingMenu.inert = !visible;
    if (!visible) {
      const advancedOptions = document.getElementById('batchAdvancedOptions');
      if (advancedOptions) advancedOptions.open = false;
    }
  }

  const summary = document.getElementById('selectedChannelsSummary');
  if (summary) {
    summary.textContent = renderBatchSummary(selectedCount);
  }

  const countBadge = document.getElementById('selectedChannelsCountBadge');
  if (countBadge) {
    countBadge.textContent = String(selectedCount);
  }

  const closeBtn = document.getElementById('batchFloatingMenuCloseBtn');
  if (closeBtn) closeBtn.disabled = selectedCount === 0 || batchBusy;

  const selectionToggle = document.getElementById('visibleSelectionToggle');
  const selectionCheckbox = document.getElementById('visibleSelectionCheckbox');
  const selectionText = document.getElementById('visibleSelectionToggleText');
  const selectionI18nKey = visibleSelectedCount > 0
    ? 'channels.batchDeselectVisible'
    : 'channels.batchSelectVisible';
  const selectionLabel = window.t(selectionI18nKey);

  if (selectionText) {
    selectionText.setAttribute('data-i18n', selectionI18nKey);
    selectionText.textContent = selectionLabel;
  }
  if (selectionToggle) {
    selectionToggle.classList.toggle('is-disabled', visibleCount === 0 || batchBusy);
    selectionToggle.setAttribute('data-i18n-title', selectionI18nKey);
    selectionToggle.title = selectionLabel;
  }
  if (selectionCheckbox) {
    selectionCheckbox.disabled = visibleCount === 0 || batchBusy;
    selectionCheckbox.checked = visibleCount > 0 && visibleSelectedCount === visibleCount;
    selectionCheckbox.indeterminate = visibleSelectedCount > 0 && visibleSelectedCount < visibleCount;
  }

  const actionBtnIDs = [
    'batchEnableChannelsBtn',
    'batchDisableChannelsBtn',
    'batchExportChannelsBtn',
    'batchDeleteChannelsBtn',
    'batchRefreshOAuthUsageBtn',
    'batchRefreshMergeBtn',
    'batchRefreshReplaceBtn',
    'batchApplyProtocolBtn',
    'batchApplyPriorityBtn',
    'batchApplyWeightBtn',
    'batchApplyCostMultiplierBtn',
    'batchApplyRPMLimitBtn',
    'batchApplyMaxConcurrencyBtn',
    'batchApplyDailyCostLimitBtn',
    'batchImportModelsBtn',
    'batchClearCooldownsBtn'
  ];
  actionBtnIDs.forEach((id) => {
    const btn = document.getElementById(id);
    if (btn) btn.disabled = selectedCount === 0 || batchBusy || btn.getAttribute?.('aria-busy') === 'true';
  });

  const checkin = document.getElementById('batchCheckInCodeBuddyBtn');
  if (checkin) {
    checkin.hidden = !channels.some(channel => supportsManualCodeBuddyCheckin(channel) && selectedChannelIds.has(normalizeSelectedChannelID(channel.id)));
    checkin.disabled = checkin.hidden || batchBusy;
  }

  const protocolMode = document.getElementById('batchProtocolTransformMode');
  if (protocolMode) protocolMode.disabled = selectedCount === 0 || batchBusy;
  ['batchPriority', 'batchWeight', 'batchCostMultiplier', 'batchRPMLimit', 'batchMaxConcurrency', 'batchDailyCostLimit'].forEach((id) => {
    const input = document.getElementById(id);
    if (input) input.disabled = selectedCount === 0 || batchBusy;
  });
}

function setBatchChannelOperationBusy(busy) {
  const floatingMenu = document.getElementById('batchFloatingMenu');
  if (floatingMenu) {
    if (busy) floatingMenu.setAttribute('aria-busy', 'true');
    else floatingMenu.removeAttribute('aria-busy');
  }
  updateBatchChannelSelectionUI();
}

function selectAllVisibleChannels() {
  const visibleChannels = getVisibleChannelsForSelection();

  if (visibleChannels.length === 0) {
    return;
  }

  visibleChannels.forEach((ch) => {
    const channelID = normalizeSelectedChannelID(ch.id);
    if (channelID) {
      selectedChannelIds.add(channelID);
    }
  });
  filterChannels();
}

function toggleVisibleChannelsSelection() {
  const visibleChannels = getVisibleChannelsForSelection();

  if (visibleChannels.length === 0) {
    return;
  }

  const hasSelectedVisibleChannel = visibleChannels.some((ch) => {
    const channelID = normalizeSelectedChannelID(ch.id);
    return channelID && selectedChannelIds.has(channelID);
  });

  if (!hasSelectedVisibleChannel) {
    selectAllVisibleChannels();
    return;
  }

  deselectVisibleChannels();
}

function deselectVisibleChannels() {
  const visibleChannels = getVisibleChannelsForSelection();

  if (visibleChannels.length === 0) {
    return;
  }

  visibleChannels.forEach((ch) => {
    const channelID = normalizeSelectedChannelID(ch.id);
    if (!channelID) return;
    selectedChannelIds.delete(channelID);
  });
  filterChannels();
}

function clearSelectedChannels() {
  if (selectedChannelIds.size === 0) return;
  selectedChannelIds.clear();
  filterChannels();
}

async function batchSetSelectedChannelsEnabled(enabled) {
  const channelIDs = getSelectedChannelIDs();
  if (channelIDs.length === 0) {
    if (window.showWarning) window.showWarning(window.t('channels.batchNoSelection'));
    return;
  }

  setBatchChannelOperationBusy(true);
  try {
    const resp = await fetchAPIWithAuth('/admin/channels/batch-enabled', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ channel_ids: channelIDs, enabled })
    });
    if (!resp.success) throw new Error(resp.error || window.t('common.failed'));

    const data = resp.data || {};
    selectedChannelIds.clear();
    if (typeof saveChannelsFilters === 'function') saveChannelsFilters();
    await reloadChannelsList();

    if (window.showSuccess) {
      window.showSuccess(window.t('channels.batchEnabledSummary', {
        action: enabled ? window.t('common.enable') : window.t('common.disable'),
        updated: data.updated || 0,
        unchanged: data.unchanged || 0,
        notFound: data.not_found_count || 0
      }));
    }
  } catch (e) {
    console.error('Batch set enabled failed', e);
    if (window.showError) window.showError(window.t('channels.batchOperationFailed', { error: e.message }));
  } finally {
    setBatchChannelOperationBusy(false);
  }
}

async function batchClearSelectedChannelCooldowns() {
  const channelIDs = getSelectedChannelIDs();
  if (channelIDs.length === 0) {
    if (window.showWarning) window.showWarning(window.t('channels.batchNoSelection'));
    return;
  }

  const clearButton = document.getElementById('batchClearCooldownsBtn');
  if (clearButton) clearButton.setAttribute('aria-busy', 'true');
  setBatchChannelOperationBusy(true);
  try {
    const resp = await fetchAPIWithAuth('/admin/channels/batch-clear-cooldowns', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ channel_ids: channelIDs })
    });
    if (!resp.success) throw new Error(resp.error || window.t('common.failed'));

    const data = resp.data || {};
    await finishBatchAdvancedUpdate();
    if (window.showSuccess) {
      window.showSuccess(window.t('channels.batchClearCooldownsSummary', {
        cleared: data.cleared || 0,
        notFound: data.not_found_count || 0
      }));
    }
  } catch (e) {
    console.error('Batch clear cooldowns failed', e);
    if (window.showError) window.showError(window.t('channels.batchOperationFailed', { error: e.message }));
  } finally {
    if (clearButton) clearButton.removeAttribute('aria-busy');
    setBatchChannelOperationBusy(false);
  }
}

async function requestBatchAdvancedPatch(patch) {
  const channelIDs = getSelectedChannelIDs();
  if (channelIDs.length === 0) {
    if (window.showWarning) window.showWarning(window.t('channels.batchNoSelection'));
    return null;
  }

  const resp = await fetchAPIWithAuth('/admin/channels/batch-advanced', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ channel_ids: channelIDs, ...patch })
  });
  if (!resp.success) throw new Error(resp.error || window.t('common.failed'));
  return resp.data || {};
}

async function finishBatchAdvancedUpdate() {
  selectedChannelIds.clear();
  if (typeof saveChannelsFilters === 'function') saveChannelsFilters();
  await reloadChannelsList();
}

async function batchSetSelectedChannelsProtocolMode() {
  if (getSelectedChannelIDs().length === 0) {
    if (window.showWarning) window.showWarning(window.t('channels.batchNoSelection'));
    return;
  }

  const modeSelect = document.getElementById('batchProtocolTransformMode');
  const mode = String(modeSelect?.value || '').trim();
  if (!['auto', 'upstream', 'local'].includes(mode)) {
    if (window.showError) window.showError(window.t('channels.batchProtocolModeInvalid'));
    return;
  }

  const applyButton = document.getElementById('batchApplyProtocolBtn');
  if (applyButton) applyButton.setAttribute('aria-busy', 'true');
  setBatchChannelOperationBusy(true);

  try {
    const data = await requestBatchAdvancedPatch({ protocol_transform_mode: mode });
    if (!data) return;
    await finishBatchAdvancedUpdate();

    if (window.showSuccess) {
      window.showSuccess(window.t('channels.batchProtocolModeSummary', {
        mode: window.t(`channels.batchProtocolModeValue.${mode}`),
        updated: data.updated || 0,
        unchanged: data.unchanged || 0,
        notFound: data.not_found_count || 0
      }));
    }
  } catch (e) {
    console.error('Batch set protocol transform mode failed', e);
    if (window.showError) window.showError(window.t('channels.batchOperationFailed', { error: e.message }));
  } finally {
    if (applyButton) applyButton.removeAttribute('aria-busy');
    setBatchChannelOperationBusy(false);
  }
}

const batchNumericSettingConfigs = {
  priority: {
    inputID: 'batchPriority',
    buttonID: 'batchApplyPriorityBtn',
    errorID: 'batchPriorityError',
    invalidKey: 'channels.batchPriorityInvalid',
    summaryKey: 'channels.batchPrioritySummary',
    summaryValueName: 'value',
    integer: true,
    min: -99999,
    max: 9999999
  },
  weight: {
    inputID: 'batchWeight',
    buttonID: 'batchApplyWeightBtn',
    errorID: 'batchWeightError',
    invalidKey: 'channels.batchWeightInvalid',
    summaryKey: 'channels.batchWeightSummary',
    summaryValueName: 'value',
    integer: true,
    min: 0,
    max: 10000
  },
  cost_multiplier: {
    inputID: 'batchCostMultiplier',
    buttonID: 'batchApplyCostMultiplierBtn',
    errorID: 'batchCostMultiplierError',
    invalidKey: 'channels.batchCostMultiplierInvalid',
    summaryKey: 'channels.batchCostMultiplierSummary',
    summaryValueName: 'multiplier',
    integer: false
  },
  rpm_limit: {
    inputID: 'batchRPMLimit',
    buttonID: 'batchApplyRPMLimitBtn',
    errorID: 'batchRPMLimitError',
    invalidKey: 'channels.batchRPMLimitInvalid',
    summaryKey: 'channels.batchRPMLimitSummary',
    summaryValueName: 'value',
    integer: true
  },
  max_concurrency: {
    inputID: 'batchMaxConcurrency',
    buttonID: 'batchApplyMaxConcurrencyBtn',
    errorID: 'batchMaxConcurrencyError',
    invalidKey: 'channels.batchMaxConcurrencyInvalid',
    summaryKey: 'channels.batchMaxConcurrencySummary',
    summaryValueName: 'value',
    integer: true
  },
  daily_cost_limit: {
    inputID: 'batchDailyCostLimit',
    buttonID: 'batchApplyDailyCostLimitBtn',
    errorID: 'batchDailyCostLimitError',
    invalidKey: 'channels.batchDailyCostLimitInvalid',
    summaryKey: 'channels.batchDailyCostLimitSummary',
    summaryValueName: 'value',
    integer: false
  }
};

async function batchSetSelectedChannelsNumericSetting(fieldName) {
  if (getSelectedChannelIDs().length === 0) {
    if (window.showWarning) window.showWarning(window.t('channels.batchNoSelection'));
    return;
  }

  const config = batchNumericSettingConfigs[fieldName];
  if (!config) return;
  const input = document.getElementById(config.inputID);
  const applyButton = document.getElementById(config.buttonID);
  const error = document.getElementById(config.errorID);
  const rawValue = String(input?.value ?? '').trim();
  const value = Number(rawValue);
  const min = config.min ?? 0;
  const max = config.max ?? Number.POSITIVE_INFINITY;
  if (rawValue === '' || !Number.isFinite(value) || value < min || value > max || (config.integer && !Number.isInteger(value))) {
    const message = window.t(config.invalidKey);
    if (input) {
      input.setAttribute('aria-invalid', 'true');
      input.focus();
    }
    if (error) {
      error.textContent = message;
      error.hidden = false;
    }
    return;
  }
  if (error) {
    error.textContent = '';
    error.hidden = true;
  }
  if (input) {
    input.setAttribute('aria-invalid', 'false');
  }
  if (applyButton) applyButton.setAttribute('aria-busy', 'true');
  setBatchChannelOperationBusy(true);

  try {
    const data = await requestBatchAdvancedPatch({ [fieldName]: value });
    if (!data) return;
    await finishBatchAdvancedUpdate();
    if (window.showSuccess) {
      const params = {
        updated: data.updated || 0,
        unchanged: data.unchanged || 0,
        notFound: data.not_found_count || 0
      };
      params[config.summaryValueName] = value;
      window.showSuccess(window.t(config.summaryKey, params));
    }
  } catch (e) {
    console.error(`Batch set ${fieldName} failed`, e);
    if (window.showError) window.showError(window.t('channels.batchOperationFailed', { error: e.message }));
  } finally {
    if (applyButton) applyButton.removeAttribute('aria-busy');
    setBatchChannelOperationBusy(false);
  }
}

async function batchSetSelectedChannelsCostMultiplier() {
  return batchSetSelectedChannelsNumericSetting('cost_multiplier');
}

async function batchSetSelectedChannelsPriority() {
  return batchSetSelectedChannelsNumericSetting('priority');
}

/**
 * @brief 批量设置所选渠道的权重
 * @return Promise<void>：提交完成或已反馈校验与接口错误
 */
async function batchSetSelectedChannelsWeight() {
  return batchSetSelectedChannelsNumericSetting('weight');
}

async function batchSetSelectedChannelsRPMLimit() {
  return batchSetSelectedChannelsNumericSetting('rpm_limit');
}

async function batchSetSelectedChannelsMaxConcurrency() {
  return batchSetSelectedChannelsNumericSetting('max_concurrency');
}

async function batchSetSelectedChannelsDailyCostLimit() {
  return batchSetSelectedChannelsNumericSetting('daily_cost_limit');
}

function batchDeleteSelectedChannels() {
  const channelIDs = getSelectedChannelIDs();
  if (channelIDs.length === 0) {
    if (window.showWarning) window.showWarning(window.t('channels.batchNoSelection'));
    return;
  }

  deletingChannelRequest = {
    type: 'batch',
    channelIDs,
    url: '/admin/channels/batch-delete',
    options: {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ channel_ids: channelIDs })
    }
  };
  const messageEl = document.getElementById('deleteModalMessage');
  if (messageEl) {
    messageEl.textContent = window.t('channels.confirmBatchDeleteMsg', { count: channelIDs.length });
  }
  document.getElementById('deleteModal').classList.add('show');
}

function summarizeBatchRefreshError(error) {
  const fallback = window.t('common.failed');
  const text = String(error || fallback).replace(/\s+/g, ' ').trim() || fallback;
  return text.length > 120 ? `${text.slice(0, 117)}...` : text;
}

function buildBatchRefreshFailureDetail(name, error) {
  const errorText = String(error || window.t('common.failed'));
  return [
    `${window.t('common.name')}: ${name}`,
    `${window.t('common.status')}: ${window.t('channels.batchRefreshStatus.failed')}`,
    `${window.t('channels.batchRefreshErrorReason')}:`,
    errorText
  ].join('\n');
}

function buildBatchRefreshResultForItem(channelID, name, item, mode) {
  const status = item && (item.status === 'updated' || item.status === 'unchanged')
    ? item.status
    : 'failed';

  if (status === 'failed') {
    const error = item && item.error ? item.error : window.t('common.failed');
    return {
      status,
      mode,
      summary: summarizeBatchRefreshError(error),
      detail: buildBatchRefreshFailureDetail(name, error)
    };
  }

  return {
    status,
    mode,
    fetched: Number(item.fetched) || 0,
    added: Number(item.added) || 0,
    removed: Number(item.removed) || 0,
    total: Number(item.total) || 0,
    warning: item.warning ? String(item.warning) : '',
    detail: item.warning ? String(item.warning) : ''
  };
}

function setBatchRefreshRowResult(channelID, result) {
  if (typeof setBatchRefreshResult === 'function') {
    setBatchRefreshResult(channelID, result);
  }
}

const MODEL_NORMALIZATION_OPTIONS_STORAGE_KEY = 'channels.modelNormalizationOptions';
const MODEL_NORMALIZATION_OPTION_INPUT_IDS = {
  lowercase_models: [
    'batchRefreshLowercaseModels',
    'quickAddLowercaseModels',
    'modelImportLowercaseModels'
  ],
  strip_model_source_prefix: [
    'batchRefreshStripModelSourcePrefix',
    'quickAddStripModelSourcePrefix',
    'modelImportStripModelSourcePrefix'
  ]
};

function getModelNormalizationOptionInputs() {
  return Object.fromEntries(
    Object.entries(MODEL_NORMALIZATION_OPTION_INPUT_IDS).map(([option, ids]) => [
      option,
      ids.map(id => document.getElementById(id)).filter(Boolean)
    ])
  );
}

function resolveModelNormalizationOptionsStorage(storage) {
  if (storage) return storage;
  try {
    return window.localStorage;
  } catch (_) {
    return null;
  }
}

function readModelNormalizationOptions(storage) {
  const fallback = { lowercase_models: false, strip_model_source_prefix: false };
  const target = resolveModelNormalizationOptionsStorage(storage);
  if (!target) return fallback;

  try {
    const saved = JSON.parse(target.getItem(MODEL_NORMALIZATION_OPTIONS_STORAGE_KEY));
    return {
      lowercase_models: saved?.lowercase_models === true,
      strip_model_source_prefix: saved?.strip_model_source_prefix === true
    };
  } catch (_) {
    return fallback;
  }
}

function applyModelNormalizationOptions(options) {
  const inputs = getModelNormalizationOptionInputs();
  Object.entries(inputs).forEach(([option, optionInputs]) => {
    optionInputs.forEach(input => { input.checked = options[option] === true; });
  });
  return options;
}

function saveModelNormalizationOptions(options, storage) {
  const normalized = {
    lowercase_models: options?.lowercase_models === true,
    strip_model_source_prefix: options?.strip_model_source_prefix === true
  };
  const target = resolveModelNormalizationOptionsStorage(storage);
  if (!target) return normalized;

  try {
    target.setItem(MODEL_NORMALIZATION_OPTIONS_STORAGE_KEY, JSON.stringify(normalized));
  } catch (_) { /* 浏览器禁用本地存储时保留当前页面状态 */ }
  return normalized;
}

function syncModelNormalizationOptions(storage) {
  return applyModelNormalizationOptions(readModelNormalizationOptions(storage));
}

function initModelNormalizationOptions(storage) {
  const options = syncModelNormalizationOptions(storage);
  const inputs = getModelNormalizationOptionInputs();

  Object.entries(inputs).forEach(([option, optionInputs]) => {
    optionInputs.forEach(input => {
      if (input.dataset.modelNormalizationOptionsBound === '1') return;
      input.addEventListener('change', () => {
        const next = readModelNormalizationOptions(storage);
        next[option] = input.checked === true;
        applyModelNormalizationOptions(saveModelNormalizationOptions(next, storage));
        updateModelImportPreview();
      });
      input.dataset.modelNormalizationOptionsBound = '1';
    });
  });
  return options;
}

function modelNormalizationOptionsForRequest(storage) {
  const options = readModelNormalizationOptions(storage);
  return {
    lowercaseModels: options.lowercase_models,
    stripModelSourcePrefix: options.strip_model_source_prefix
  };
}

const BATCH_REFRESH_CHANNEL_CONCURRENCY = 4;

async function batchRefreshSelectedChannels(mode) {
  const channelIDs = getSelectedChannelIDs();
  if (channelIDs.length === 0) {
    if (window.showWarning) window.showWarning(window.t('channels.batchNoSelection'));
    return;
  }

  if (mode === 'replace' && !await window.showConfirm({
    message: window.t('channels.batchRefreshReplaceConfirm', { count: channelIDs.length }),
    danger: true
  })) {
    return;
  }

  const normalizationOptions = readModelNormalizationOptions();
  const lowercaseModels = normalizationOptions.lowercase_models;
  const stripModelSourcePrefix = normalizationOptions.strip_model_source_prefix;

  if (typeof clearAllBatchRefreshResults === 'function') {
    clearAllBatchRefreshResults();
  }

  setBatchChannelOperationBusy(true);
  try {

  const total = channelIDs.length;
  const modeLabel = mode === 'replace' ? window.t('channels.batchModeReplace') : window.t('channels.batchModeMerge');

  // 创建持久化进度通知
  const progressEl = document.createElement('div');
  progressEl.style.cssText = [
    'background: var(--glass-bg)', 'backdrop-filter: blur(16px)',
    'border: 1px solid var(--info-300)', 'border-radius: var(--radius-lg)',
    'padding: var(--space-4) var(--space-6)', 'color: var(--neutral-900)',
    'font-weight: var(--font-medium)', 'max-width: 420px',
    'box-shadow: 0 10px 25px rgba(0,0,0,0.12)', 'pointer-events: auto',
    'opacity: 0', 'transform: translateX(20px)',
    'transition: all var(--duration-normal) var(--timing-function)'
  ].join(';');

  const titleSpan = document.createElement('div');
  titleSpan.style.marginBottom = 'var(--space-2)';
  titleSpan.textContent = window.t('channels.batchRefreshProgress', { current: 0, total, mode: modeLabel });
  progressEl.appendChild(titleSpan);

  const barOuter = document.createElement('div');
  barOuter.style.cssText = 'height:4px;background:var(--neutral-200);border-radius:2px;overflow:hidden;margin-bottom:var(--space-2)';
  const barInner = document.createElement('div');
  barInner.style.cssText = 'height:100%;width:0%;background:var(--primary-500);border-radius:2px;transition:width 0.3s ease';
  barOuter.appendChild(barInner);
  progressEl.appendChild(barOuter);

  const detailSpan = document.createElement('div');
  detailSpan.style.cssText = 'font-size:0.85em;color:var(--neutral-600)';
  progressEl.appendChild(detailSpan);

  const host = typeof window.ensureNotifyHost === 'function'
    ? window.ensureNotifyHost()
    : document.body;
  host.appendChild(progressEl);
  requestAnimationFrame(() => { progressEl.style.opacity = '1'; progressEl.style.transform = 'translateX(0)'; });

  let updated = 0, unchanged = 0, failed = 0, completed = 0, nextIndex = 0;

  const refreshChannel = async (channelID) => {
    const info = channels.find(c => c.id === channelID);
    const name = info ? info.name : `#${channelID}`;
    setBatchRefreshRowResult(channelID, { status: 'processing', mode });

    try {
      const resp = await fetchAPIWithAuth('/admin/channels/models/refresh-batch', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          channel_ids: [channelID],
          mode,
          lowercase_models: lowercaseModels,
          strip_model_source_prefix: stripModelSourcePrefix
        })
      });

      if (!resp.success) throw new Error(resp.error || window.t('common.failed'));

      const item = ((resp.data || {}).results || [])[0] || {};
      const rowResult = buildBatchRefreshResultForItem(channelID, name, item, mode);
      if (item.status === 'updated') {
        updated++;
      } else if (item.status === 'unchanged') {
        unchanged++;
      } else {
        failed++;
      }
      setBatchRefreshRowResult(channelID, rowResult);
    } catch (e) {
      failed++;
      const errorMessage = e && e.message ? e.message : window.t('common.failed');
      setBatchRefreshRowResult(channelID, {
        status: 'failed',
        mode,
        summary: summarizeBatchRefreshError(errorMessage),
        detail: buildBatchRefreshFailureDetail(name, errorMessage)
      });
    }

    completed++;
    titleSpan.textContent = window.t('channels.batchRefreshProgress', { current: completed, total, mode: modeLabel });
    barInner.style.width = `${(completed / total * 100).toFixed(0)}%`;
    detailSpan.textContent = window.t('channels.batchRefreshCounts', { updated, unchanged, failed });
  };

  // 有上限地并发刷新；每个渠道仍单独请求，以便逐行展示结果
  const refreshWorker = async () => {
    while (nextIndex < total) {
      await refreshChannel(channelIDs[nextIndex++]);
    }
  };
  await Promise.all(Array.from({ length: Math.min(BATCH_REFRESH_CHANNEL_CONCURRENCY, total) }, refreshWorker));

  // 完成：更新进度条到100%
  barInner.style.width = '100%';
  titleSpan.textContent = window.t('channels.batchRefreshSummary', { mode: modeLabel, updated, unchanged, failed });

  if (failed > 0) {
    progressEl.style.borderColor = 'var(--error-300)';
    detailSpan.textContent = window.t('channels.batchRefreshInlineFailedHint', { failed });
  } else {
    progressEl.style.borderColor = 'var(--success-400)';
    detailSpan.textContent = '';
  }

  // 关闭动画辅助函数
  function dismissProgress() {
    progressEl.style.opacity = '0';
    progressEl.style.transform = 'translateX(20px)';
    setTimeout(() => { if (progressEl.parentNode) progressEl.parentNode.removeChild(progressEl); }, 320);
  }

  // 操作按钮栏：复制 + 关闭
  const actionBar = document.createElement('div');
  actionBar.style.cssText = 'display:flex;justify-content:flex-end;gap:var(--space-2);margin-top:var(--space-3)';

  const closeBtn = document.createElement('button');
  closeBtn.textContent = '✕';
  closeBtn.style.cssText = 'padding:2px 8px;font-size:0.9em;border:1px solid var(--neutral-300);border-radius:var(--radius-base);background:var(--neutral-50);color:var(--neutral-700);cursor:pointer;font-weight:bold';
  closeBtn.onclick = dismissProgress;
  actionBar.appendChild(closeBtn);

  progressEl.appendChild(actionBar);

  setTimeout(dismissProgress, 10000);

  selectedChannelIds.clear();
  if (typeof saveChannelsFilters === 'function') saveChannelsFilters();
  await reloadChannelsList();
  updateBatchChannelSelectionUI();
  } finally {
    setBatchChannelOperationBusy(false);
  }
}

function batchEnableSelectedChannels() {
  return batchSetSelectedChannelsEnabled(true);
}

function batchDisableSelectedChannels() {
  return batchSetSelectedChannelsEnabled(false);
}

function batchRefreshSelectedChannelsMerge() {
  return batchRefreshSelectedChannels('merge');
}

function batchRefreshSelectedChannelsReplace() {
  return batchRefreshSelectedChannels('replace');
}

/**
 * @brief 为可克隆类型加载源配置并准备新渠道编辑表单。
 * @param id 源渠道 ID。
 * @param name 源渠道名称，用于生成克隆名称。
 * @return Promise<void>：完成克隆表单准备；源不存在或加载失败时不创建。
 * @throw Error 后续下拉或表单依赖初始化失败且未被捕获时。
 * @note Loomy 复用会话编辑器并引用已验证源渠道，保存时不将会话降级为 API Key。
 */
async function copyChannel(id, name) {
  const source = channels.find(c => Number(c.id) === Number(id));
  if (!source) return;
  if (source.auth_type === 'loomy_session') return editChannel(source.id, { copy: true });

  // 列表可能只是摘要，复制时从同一编辑快照读取完整模型和 Key。
  const loadVersion = ++channelEditorLoadVersion;
  let snapshot;
  try {
    snapshot = await fetchDataWithAuth(`/admin/channels/${id}/editor`);
    if (!snapshot?.channel || !Array.isArray(snapshot.keys)) throw new Error('Incomplete channel editor snapshot');
  } catch (error) {
    if (loadVersion !== channelEditorLoadVersion) return;
    console.error('Failed to load channel copy', error);
    window.showError(window.t('channels.loadChannelsFailed'));
    return;
  }
  if (loadVersion !== channelEditorLoadVersion) return;
  const channel = snapshot.channel;
  const copiedName = generateCopyName(name);

  copyingChannelId = null;
  editingChannelId = null;
  channelEditorETag = null;
  editingChannelAuthType = channel.auth_type === 'system_one' ? 'system_one' : 'api_key';
  clearChannelDuplicateHint();
  currentChannelKeyCooldowns = [];
  resetModalKeyStatusFilter();
  setChannelModalTitle('channels.copyChannel');
  document.getElementById('channelName').value = copiedName;
  setInlineURLTableData(channel.urls);

  setInlineKeyTableDataFromAPI(snapshot.keys);

  inlineKeyVisible = true;
  document.getElementById('inlineEyeIcon').style.display = 'none';
  document.getElementById('inlineEyeOffIcon').style.display = 'block';
  // 复制渠道不复制管理凭据；新草稿没有管理类型，因此也不显示倍率获取按钮。
  invokeChannelEditorAction('resetManagementAccountDraft', null, channel.urls || [], channel.auth_type);
  renderInlineKeyTable();

  await ensureProtocolTransformModeCombobox(channel.protocol_transform_mode);
  if (loadVersion !== channelEditorLoadVersion) return;
  scheduleChannelDuplicateHintCheck();
  document.getElementById('channelPriority').value = channel.priority;
  document.getElementById('channelWeight').value = channel.weight > 0 ? String(channel.weight) : '';
  document.getElementById('channelRPMLimit').value = channel.rpm_limit || 0;
  document.getElementById('channelMaxConcurrency').value = String(channel.max_concurrency || 0);
  document.getElementById('channelDailyCostLimit').value = channel.daily_cost_limit || 0;
  document.getElementById('channelEnabled').checked = true;
  const websocketCheckbox = document.getElementById('channelWebsockets');
  if (websocketCheckbox) websocketCheckbox.checked = !!channel.websockets;
  const quotaPassthroughCheckbox = document.getElementById('channelOAuthQuotaPassthrough');
  if (quotaPassthroughCheckbox) quotaPassthroughCheckbox.checked = channel.oauth_quota_passthrough === true;
  document.getElementById('channelScheduledCheckEnabled').checked = !!channel.scheduled_check_enabled;
  document.getElementById('channelScheduledCheckModel').value = channel.scheduled_check_model || '';
  document.getElementById('channelScheduledCheckIntervalMinutes').value = channel.scheduled_check_interval_minutes ?? 300;
  document.getElementById('channelScheduledCheckStartTime').value = channel.scheduled_check_start_time ?? '00:00';
  setChannelReachabilityFields(channel);
  const proxyUrlInput = document.getElementById('channelProxyURL');
  if (proxyUrlInput) proxyUrlInput.value = channel.proxy_url || '';
  const availableTimeStart = document.getElementById('channelAvailableTimeStart');
  const availableTimeEnd = document.getElementById('channelAvailableTimeEnd');
  if (availableTimeStart) availableTimeStart.value = channel.available_time_start || '';
  if (availableTimeEnd) availableTimeEnd.value = channel.available_time_end || '';
  const retryOtherKeysCheckbox = document.getElementById('channelRetryOtherKeysOnFailure');
  if (retryOtherKeysCheckbox) retryOtherKeysCheckbox.checked = !!channel.retry_other_keys_on_failure;
  const sameChannelRetriesInput = document.getElementById('channelSameChannelRetries');
  if (sameChannelRetriesInput) sameChannelRetriesInput.value = String(channel.same_channel_retries || 0);

  // 加载模型配置（新格式：models是 {model, redirect_model} 数组）
  redirectTableData = (channel.models || []).map(m => ({
    model: m.model || '',
    redirect_model: m.redirect_model || '',
    disabled: !!m.disabled,
    ...rowPricingField(m.pricing)
  }));
  selectedModelIndices.clear();
  currentModelFilter = '';
  const modelFilterInput = document.getElementById('modelFilterInput');
  if (modelFilterInput) modelFilterInput.value = '';
  renderRedirectTable();
  syncScheduledCheckModelState();

  resetChannelFormDirty();
  showChannelEditorDrawer();
  scheduleChannelEditorTableSizingSync();
}

function generateCopyName(originalName) {
  const suffix = window.t('channels.copySuffix');
  // 匹配带有 " - 复制" 或 " - Copy" 后缀的名称
  const copyPattern = new RegExp(`^(.+?)(?:\\s*-\\s*${suffix}(?:\\s*(\\d+))?)?$`);
  const match = originalName.match(copyPattern);

  if (!match) {
    return originalName + ' - ' + suffix;
  }

  const baseName = match[1];
  const copyNumber = match[2] ? parseInt(match[2]) + 1 : 1;

  const proposedName = copyNumber === 1 ? `${baseName} - ${suffix}` : `${baseName} - ${suffix} ${copyNumber}`;

  const existingNames = channels.map(c => c.name.toLowerCase());
  if (existingNames.includes(proposedName.toLowerCase())) {
    return generateCopyName(proposedName);
  }

  return proposedName;
}

function getModelImportFormat() {
  return document.querySelector('input[name="modelImportFormat"]:checked')?.value === 'json'
    ? 'json'
    : 'text';
}

function parseModels(input, format = getModelImportFormat()) {
  const entries = format === 'json'
    ? window.ModelEntryParser.parseJSONModelEntries(input)
    : window.ModelEntryParser.parseModelEntries(input);
  const options = readModelNormalizationOptions();
  if (!options.lowercase_models && !options.strip_model_source_prefix) return entries;
  return window.ModelEntryParser.normalizeModelEntries(entries, options);
}

function setModelImportError(message = '') {
  const textarea = document.getElementById('modelImportTextarea');
  const error = document.getElementById('modelImportError');
  const hasError = Boolean(message);
  if (textarea) textarea.setAttribute('aria-invalid', hasError ? 'true' : 'false');
  if (!error) return;
  error.textContent = message;
  error.hidden = !hasError;
}

function modelImportErrorMessage(error) {
  const item = Number.isInteger(error?.index) ? error.index + 1 : 0;
  const keys = {
    invalid_json: 'channels.modelImportJsonInvalid',
    array_required: 'channels.modelImportJsonArrayRequired',
    invalid_entry: 'channels.modelImportJsonEntryInvalid',
    model_required: 'channels.modelImportJsonModelRequired',
    gateway_model_required: 'channels.modelImportJsonGatewayModelRequired',
    invalid_model: 'channels.modelImportJsonModelInvalid',
    invalid_redirect_model: 'channels.modelImportJsonRedirectInvalid',
    invalid_disabled: 'channels.modelImportJsonDisabledInvalid'
  };
  const key = keys[error?.code];
  return key
    ? window.t(key, { item })
    : window.t('channels.modelImportJsonInvalid');
}

function switchModelImportFormat(format) {
  const normalizedFormat = format === 'json' ? 'json' : 'text';
  const textarea = document.getElementById('modelImportTextarea');
  const label = document.getElementById('modelImportInputLabel');
  const hint = document.getElementById('modelImportInputHint');
  const textHelp = document.getElementById('modelImportTextHelp');
  const jsonHelp = document.getElementById('modelImportJSONHelp');
  const formatInput = document.querySelector(`input[name="modelImportFormat"][value="${normalizedFormat}"]`);

  if (formatInput) formatInput.checked = true;
  if (label) {
    const key = normalizedFormat === 'json' ? 'channels.inputModelJSON' : 'channels.inputModelNames';
    label.setAttribute('data-i18n', key);
    label.textContent = window.t(key);
  }
  if (hint) {
    const key = normalizedFormat === 'json' ? 'channels.modelJSONHint' : 'channels.modelSeparatorHint';
    hint.setAttribute('data-i18n', key);
    hint.textContent = window.t(key);
  }
  if (textarea) {
    const key = normalizedFormat === 'json'
      ? 'channels.modelImportJSONPlaceholder'
      : 'channels.modelImportPlaceholder';
    textarea.setAttribute('data-i18n-placeholder', key);
    textarea.placeholder = window.t(key);
  }
  if (textHelp) textHelp.hidden = normalizedFormat === 'json';
  if (jsonHelp) jsonHelp.hidden = normalizedFormat !== 'json';

  setModelImportError();
  updateModelImportPreview();
}

function addRedirectRow() {
  openModelImportModal();
}

function setModelImportText(element, key) {
  if (!element) return;
  element.setAttribute('data-i18n', key);
  element.textContent = window.t(key);
}

function openModelImportModal(target = 'channel') {
  modelImportTarget = target === 'batch' ? 'batch' : 'channel';
  modelImportTrigger = document.activeElement;
  syncModelNormalizationOptions();
  document.getElementById('modelImportTextarea').value = '';
  document.getElementById('modelImportPreviewContent').classList.add('hidden');
  const batchImport = modelImportTarget === 'batch';
  const modeFieldset = document.getElementById('modelImportModeFieldset');
  if (modeFieldset) modeFieldset.hidden = !batchImport;
  const appendMode = document.querySelector('input[name="modelImportMode"][value="append"]');
  if (appendMode) appendMode.checked = true;
  setModelImportText(document.getElementById('modelImportTitle'), batchImport
    ? 'channels.batchImportModelsTitle'
    : 'channels.importModelsTitle');
  setModelImportText(document.getElementById('modelImportPreviewLabel'), batchImport
    ? 'channels.batchParseSuccessModel'
    : 'channels.parseSuccessModel');
  setModelImportText(document.getElementById('modelImportConfirmBtn'), batchImport
    ? 'channels.batchImportModelsConfirm'
    : 'channels.confirmAdd');
  switchModelImportFormat('text');
  const modal = document.getElementById('modelImportModal');
  if (batchImport) {
    document.querySelector('.app-container')?.setAttribute('inert', '');
  } else {
    document.getElementById('channelModal')?.setAttribute('inert', '');
  }
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  setTimeout(() => document.getElementById('modelImportTextarea').focus(), 100);
}

function closeModelImportModal(restoreFocus = true) {
  const modal = document.getElementById('modelImportModal');
  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.getElementById('channelModal')?.removeAttribute('inert');
  document.querySelector('.app-container')?.removeAttribute('inert');
  if (restoreFocus) modelImportTrigger?.focus?.();
  modelImportTrigger = null;
  modelImportTarget = 'channel';
}

function openBatchModelImportModal() {
  if (getSelectedChannelIDs().length === 0) {
    if (window.showWarning) window.showWarning(window.t('channels.batchNoSelection'));
    return;
  }
  openModelImportModal('batch');
}

function updateModelImportPreview() {
  const textarea = document.getElementById('modelImportTextarea');
  if (!textarea) return;

  const input = textarea.value.trim();
  const previewContent = document.getElementById('modelImportPreviewContent');
  const countSpan = document.getElementById('modelImportCount');

  setModelImportError();
  if (input) {
    try {
      const models = parseModels(input);
      if (models.length > 0) {
        countSpan.textContent = models.length;
        previewContent.classList.remove('hidden');
      } else {
        previewContent.classList.add('hidden');
      }
    } catch (_) {
      previewContent.classList.add('hidden');
    }
  } else {
    previewContent.classList.add('hidden');
  }
}

function setupModelImportPreview() {
  const textarea = document.getElementById('modelImportTextarea');
  if (!textarea || textarea.dataset.modelImportPreviewBound === '1') return;

  textarea.addEventListener('input', updateModelImportPreview);
  textarea.dataset.modelImportPreviewBound = '1';

  const modal = document.getElementById('modelImportModal');
  if (!modal || modal.dataset.modelImportEventsBound === '1') return;
  modal.addEventListener('click', event => {
    if (event.target === modal) closeModelImportModal();
  });
  document.addEventListener('keydown', event => {
    if (!modal.classList.contains('show')) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      closeModelImportModal();
      return;
    }
    if (event.key !== 'Tab') return;

    const focusable = Array.from(modal.querySelectorAll(
      'button:not([disabled]), input:not([disabled]), textarea:not([disabled])'
    )).filter(element => !element.closest('[hidden]'));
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
  modal.dataset.modelImportEventsBound = '1';
}

async function confirmModelImport() {
  const textarea = document.getElementById('modelImportTextarea');
  const input = textarea.value.trim();

  if (!input) {
    setModelImportError(window.t('channels.modelImportInputRequired'));
    textarea.focus();
    return;
  }

  let newModels;
  try {
    newModels = parseModels(input);
    setModelImportError();
  } catch (error) {
    setModelImportError(modelImportErrorMessage(error));
    textarea.focus();
    return;
  }
  if (newModels.length === 0) {
    setModelImportError(window.t('channels.noValidModelParsed'));
    textarea.focus();
    return;
  }

  if (modelImportTarget === 'batch') {
    const mode = document.querySelector('input[name="modelImportMode"]:checked')?.value === 'replace'
      ? 'replace'
      : 'append';
    const channelCount = getSelectedChannelIDs().length;
    if (mode === 'replace' && !await window.showConfirm({
      message: window.t('channels.batchModelImportReplaceConfirm', { count: channelCount }),
      danger: true
    })) {
      return;
    }

    const confirmButton = document.getElementById('modelImportConfirmBtn');
    if (confirmButton) confirmButton.disabled = true;
    textarea.disabled = true;
    try {
      const data = await requestBatchAdvancedPatch({
        model_import_mode: mode,
        models: newModels
      });
      if (!data) return;
      closeModelImportModal(false);
      await finishBatchAdvancedUpdate();
      document.getElementById('visibleSelectionCheckbox')?.focus();
      if (window.showSuccess) {
        window.showSuccess(window.t('channels.batchModelImportSummary', {
          mode: window.t(`channels.batchModelImportModeValue.${mode}`),
          updated: data.updated || 0,
          unchanged: data.unchanged || 0,
          notFound: data.not_found_count || 0
        }));
      }
    } catch (error) {
      console.error('Batch import models failed', error);
      setModelImportError(window.t('channels.batchOperationFailed', { error: error.message }));
    } finally {
      textarea.disabled = false;
      if (confirmButton) confirmButton.disabled = false;
      if (document.getElementById('modelImportModal')?.classList.contains('show')) textarea.focus();
      updateBatchChannelSelectionUI();
    }
    return;
  }

  // 同名不同目标是独立配置行；只跳过完全相同的行。
  const existingModels = new Set(
    redirectTableData
      .map(r => `${(r.model || '').trim().toLowerCase()}\u0000${(r.redirect_model || r.model || '').trim().toLowerCase()}`)
      .filter(Boolean)
  );
  let addedCount = 0;

  newModels.forEach(entry => {
    const modelKey = `${entry.model.toLowerCase()}\u0000${(entry.redirect_model || entry.model).toLowerCase()}`;
    if (!existingModels.has(modelKey)) {
      redirectTableData.push({
        model: entry.model,
        redirect_model: entry.redirect_model,
        disabled: !!entry.disabled,
        ...(entry.pricing ? { pricing: entry.pricing } : {})
      });
      existingModels.add(modelKey);
      addedCount++;
    }
  });

  renderRedirectTable();
  closeModelImportModal();
  if (addedCount > 0) markChannelFormDirty();

  if (addedCount > 0) {
    const duplicateCount = newModels.length - addedCount;
    const msg = duplicateCount > 0
      ? window.t('channels.modelAddedWithDuplicates', { added: addedCount, duplicates: duplicateCount })
      : window.t('channels.modelAddedSuccess', { added: addedCount });
    window.showNotification(msg, 'success');
  } else {
    window.showNotification(window.t('channels.allModelsExist'), 'info');
  }
}

function getModelsForExport(rows, selectedIndices) {
  const sourceRows = selectedIndices?.size > 0
    ? (rows || []).filter((_, index) => selectedIndices.has(index))
    : rows;
  return collectModelsForSubmit(sourceRows);
}

function exportChannelModels() {
  const selectedIndices = typeof selectedModelIndices !== 'undefined' ? selectedModelIndices : null;
  const models = getModelsForExport(redirectTableData, selectedIndices);
  const text = window.ModelEntryParser.serializeModelEntries(models);
  if (!text) {
    if (window.showWarning) window.showWarning(window.t('channels.noModelsToExport'));
    return;
  }

  const blob = new Blob([text], { type: 'text/plain;charset=utf-8' });
  const url = URL.createObjectURL(blob);
  const link = document.createElement('a');
  link.href = url;
  link.download = 'channel-models.txt';
  document.body.appendChild(link);
  link.click();
  document.body.removeChild(link);
  URL.revokeObjectURL(url);
  if (window.showSuccess) window.showSuccess(window.t('channels.modelsExported', { count: models.length }));
}

function deleteRedirectModelsAtIndices(indices) {
  const deletedIndices = [...new Set(indices)]
    .filter(index => Number.isInteger(index) && index >= 0 && index < redirectTableData.length)
    .sort((a, b) => b - a);
  if (deletedIndices.length === 0) return false;

  const deleted = new Set(deletedIndices);
  deletedIndices.forEach(index => redirectTableData.splice(index, 1));

  const newSelectedIndices = new Set();
  selectedModelIndices.forEach(index => {
    if (deleted.has(index)) return;
    const shift = deletedIndices.filter(deletedIndex => deletedIndex < index).length;
    newSelectedIndices.add(index - shift);
  });
  selectedModelIndices.clear();
  newSelectedIndices.forEach(index => selectedModelIndices.add(index));
  syncInlineKeyModelScopesWithConfiguredModels();
  return true;
}

function deleteRedirectRow(index) {
  if (!deleteRedirectModelsAtIndices([index])) return;
  renderRedirectTable();
  markChannelFormDirty();
}

function updateRedirectRow(index, field, value) {
  if (redirectTableData[index]) {
    const nextValue = value.trim();
    if (redirectTableData[index][field] === nextValue) return;

    redirectTableData[index][field] = nextValue;

    // 用户改动模型配置后，原运行态已不再对应当前行。
    redirectTableData[index].cooldown_until = '';
    redirectTableData[index].cooldown_remaining_ms = 0;

    if (field === 'model') {
      markChannelFormDirty();
      renderRedirectTable();
      return;
    }

    const tbody = document.getElementById('redirectTableBody');
    const row = tbody?.querySelector(`.redirect-from-input[data-index="${index}"]`)?.closest('tr');
    if (row) {
      const statusCell = row.querySelector('.redirect-col-status');
      if (statusCell) {
        renderRedirectModelStatus(statusCell, redirectTableData[index]);
      }
      configureRedirectModelActions(row, redirectTableData[index], index);
    }

    markChannelFormDirty();
  }
}

function toggleModelDisabledState(rows, index) {
  const row = rows?.[index];
  if (!row) return false;
  row.disabled = !row.disabled;
  return true;
}

function toggleRedirectModelDisabled(index) {
  if (!toggleModelDisabledState(redirectTableData, index)) return;
  renderRedirectTable();
  document.querySelector(`#redirectTableBody .redirect-model-toggle-btn[data-index="${index}"]`)?.focus();
  markChannelFormDirty();
}

async function testRedirectModel(index, button) {
  const redirect = redirectTableData[index];
  const modelName = String(redirect?.model || '').trim();
  if (!redirect || !modelName) {
    if (window.showWarning) window.showWarning(window.t('channels.modelNameRequiredForTest'));
    return false;
  }
  if (!editingChannelId || channelFormDirty) {
    if (window.showWarning) window.showWarning(window.t('channels.saveBeforeModelTest'));
    return false;
  }
  if (button) {
    button.disabled = true;
    button.setAttribute('aria-busy', 'true');
  }
  try {
    const opened = await testChannel({
      id: editingChannelId,
      name: document.getElementById('channelName').value,
      urls: getValidInlineURLConfigs(),
      models: redirectTableData
    }, modelName, String(redirect.redirect_model || modelName).trim());
    return !!opened;
  } catch (error) {
    console.error('Model test failed', error);
    if (window.showError) {
      window.showError(window.t('channels.test.requestFailed') + error.message);
    }
    return false;
  } finally {
    if (button?.isConnected) {
      const currentRedirect = redirectTableData[index];
      button.disabled = !String(currentRedirect?.model || '').trim();
      button.removeAttribute('aria-busy');
    }
  }
}

/**
 * 使用模板引擎创建重定向行元素
 * @param {Object} redirect - 重定向数据
 * @param {number} index - 配置数组索引
 * @param {number} displayIndex - 当前表格行号
 * @returns {HTMLElement|null} 表格行元素
 */
function createRedirectRow(redirect, index, displayIndex) {
  const modelName = redirect.model || '';
  const rowData = {
    index: index,
    displayIndex: displayIndex,
    from: modelName,
    to: redirect.redirect_model || '',
    toPlaceholder: modelName || window.t('channels.leaveEmptyNoRedirect'),
    mobileLabelModel: window.t('channels.modal.modelName'),
    mobileLabelTarget: window.t('channels.modal.redirectTarget'),
    mobileLabelStatus: window.t('common.status')
  };

  const row = TemplateEngine.render('tpl-redirect-row', rowData);
  if (!row) {
    console.error('[Channels] Template tpl-redirect-row not found');
    return null;
  }

  // 设置复选框选中状态
  const checkbox = row.querySelector('.model-checkbox');
  if (checkbox) {
    checkbox.checked = selectedModelIndices.has(index);
  }

  const statusCell = row.querySelector('.redirect-col-status');
  if (statusCell) {
    renderRedirectModelStatus(statusCell, redirect);
  }
  configureRedirectModelActions(row, redirect, index);

  return row;
}

function renderRedirectModelStatus(statusCell, redirect) {
  statusCell.replaceChildren();

  if (redirect.disabled) {
    appendRedirectModelStatus(statusCell, 'disabled', [window.t('channels.modelStatusDisabled')]);
  } else {
    renderActiveRedirectModelStatus(statusCell, redirect);
  }
  const pricingSummary = window.ChannelModelPricing?.formatChannelModelPricingSummary(redirect.pricing);
  if (pricingSummary) {
    appendRedirectModelStatus(statusCell, 'pricing', [pricingSummary]);
  }
}

function configureRedirectModelPriceAction(row, redirect, index) {
  const priceButton = row.querySelector('.redirect-model-price-btn');
  if (!priceButton) return;
  const modelName = String(redirect.model || '').trim();
  const summary = window.ChannelModelPricing?.formatChannelModelPricingSummary(redirect.pricing) || '';
  const title = modelName === '*'
    ? window.t('channels.modelPricing.wildcardUnsupported')
    : summary || window.t('channels.modelPricing.setPrice');
  priceButton.dataset.index = String(index);
  priceButton.title = title;
  priceButton.setAttribute('aria-label', title);
  priceButton.disabled = !modelName || modelName === '*';
  priceButton.classList.toggle('is-active', Boolean(summary));
}

function configureRedirectModelActions(row, redirect, index) {
  configureRedirectModelPriceAction(row, redirect, index);
  const toggleButton = row.querySelector('.redirect-model-toggle-btn');
  if (!toggleButton) return;
  toggleButton.dataset.index = String(index);
  const toggleTitle = redirect.disabled
    ? window.t('channels.enableThisModel')
    : window.t('channels.disableThisModel');
  toggleButton.title = toggleTitle;
  toggleButton.setAttribute('aria-label', toggleTitle);
  toggleButton.innerHTML = redirect.disabled
    ? '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><circle cx="12" cy="12" r="10"/><line x1="4.93" y1="4.93" x2="19.07" y2="19.07"/></svg>'
    : '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" aria-hidden="true"><path d="M22 11.08V12a10 10 0 1 1-5.93-9.14"/><polyline points="22 4 12 14.01 9 11.01"/></svg>';

  const testButton = row.querySelector('.redirect-model-test-btn');
  if (!testButton) return;
  const modelName = String(redirect.model || '').trim();
  const testTitle = modelName
    ? window.t('channels.testThisModel')
    : window.t('channels.modelNameRequiredForTest');
  testButton.dataset.index = String(index);
  testButton.title = testTitle;
  testButton.setAttribute('aria-label', testTitle);
  testButton.disabled = !modelName;
}

function renderActiveRedirectModelStatus(statusCell, redirect) {
  const cooldownUntilMS = Date.parse(redirect.cooldown_until || '');
  const responseRemainingMS = Number(redirect.cooldown_remaining_ms || 0);
  const cooldownRemainingMS = Number.isFinite(cooldownUntilMS)
    ? Math.max(0, cooldownUntilMS - Date.now())
    : Math.max(0, responseRemainingMS);
  if (cooldownRemainingMS > 0) {
    const badge = TemplateEngine.render('tpl-cooldown-badge', {
      text: formatCooldownRecoveryTime(cooldownRemainingMS, 'channels.status.daysHoursUntilRecovery')
    });
    if (badge) {
      badge.classList.add('redirect-model-cooldown-badge');
      statusCell.appendChild(badge);
    }
  }
}

function appendRedirectModelStatus(statusCell, modifier, lines) {
  const status = document.createElement('div');
  status.className = `redirect-model-status redirect-model-status--${modifier}`;
  for (const text of lines) {
    const line = document.createElement('span');
    line.textContent = text;
    status.appendChild(line);
  }
  statusCell.appendChild(status);
}

/**
 * 初始化重定向表格事件委托 (替代inline onchange/onclick)
 */
function initRedirectTableEventDelegation() {
  const tbody = document.getElementById('redirectTableBody');
  if (!tbody || tbody.dataset.delegated) return;

  tbody.dataset.delegated = 'true';

  // 处理输入框变更
  tbody.addEventListener('change', (e) => {
    const checkbox = e.target.closest('.model-checkbox');
    if (checkbox) {
      const index = parseInt(checkbox.dataset.index, 10);
      toggleModelSelection(index, checkbox.checked);
      return;
    }

    const fromInput = e.target.closest('.redirect-from-input');
    if (fromInput) {
      const index = parseInt(fromInput.dataset.index, 10);
      updateRedirectRow(index, 'model', fromInput.value);
      return;
    }

    const toInput = e.target.closest('.redirect-to-input');
    if (toInput) {
      const index = parseInt(toInput.dataset.index, 10);
      updateRedirectRow(index, 'redirect_model', toInput.value);
    }
  });

  // 处理模型操作按钮点击
  tbody.addEventListener('click', (e) => {
    const toggleBtn = e.target.closest('.redirect-model-toggle-btn');
    if (toggleBtn) {
      const index = parseInt(toggleBtn.dataset.index, 10);
      toggleRedirectModelDisabled(index);
      return;
    }

    const priceBtn = e.target.closest('.redirect-model-price-btn');
    if (priceBtn) {
      const index = parseInt(priceBtn.dataset.index, 10);
      window.openChannelModelPricingModal?.(index, priceBtn);
      return;
    }

    const testBtn = e.target.closest('.redirect-model-test-btn');
    if (testBtn) {
      const index = parseInt(testBtn.dataset.index, 10);
      void testRedirectModel(index, testBtn);
      return;
    }

    const deleteBtn = e.target.closest('.redirect-delete-btn');
    if (deleteBtn) {
      const index = parseInt(deleteBtn.dataset.index, 10);
      deleteRedirectRow(index);
      return;
    }

    const lowercaseBtn = e.target.closest('.lowercase-btn');
    if (lowercaseBtn) {
      const index = parseInt(lowercaseBtn.dataset.index, 10);
      const row = lowercaseBtn.closest('tr');
      const fromInput = row?.querySelector('.redirect-from-input');
      if (fromInput && fromInput.value) {
        const lowercased = fromInput.value.toLowerCase();
        fromInput.value = lowercased;
        updateRedirectRow(index, 'model', lowercased);
      }
    }
  });
}

/**
 * 按请求模型名称排序显示，保留原数组索引用于编辑和批量操作。
 */
function getVisibleModelIndices() {
  const keyword = currentModelFilter.toLowerCase();
  return redirectTableData
    .map((item, index) => {
      if (!keyword) return index;
      const model = (item.model || '').toLowerCase();
      const redirect = (item.redirect_model || '').toLowerCase();
      if (model.includes(keyword) || redirect.includes(keyword)) {
        return index;
      }
      return null;
    })
    .filter(index => index !== null)
    .sort((left, right) =>
      (redirectTableData[left].model || '').localeCompare(redirectTableData[right].model || '') || left - right);
}

/**
 * @brief 当前模型表窗口的清理函数，替换筛选结果前解绑。
 */
let disposeRedirectRows = null;

/**
 * @brief 立即筛选模型名和重定向目标，不改动定时检测配置。
 * @param keyword 搜索框文本。
 */
function filterModelsByKeyword(keyword) {
  currentModelFilter = (keyword || '').trim();
  renderRedirectTable(true);
}

/**
 * @brief 按完整结果同步选择状态，只挂载抽屉视口附近的配置行。
 * @param filterOnly 仅搜索时跳过与模型配置变更相关的同步。
 */
function renderRedirectTable(filterOnly = false) {
  const tbody = document.getElementById('redirectTableBody');
  disposeRedirectRows?.();
  disposeRedirectRows = null;
  const visibleIndices = getVisibleModelIndices();
  updateSelectAllModelsCheckbox(visibleIndices);
  if (!filterOnly) {
    document.getElementById('redirectCount').textContent = redirectTableData.filter(r => r.model && r.model.trim()).length;
    syncScheduledCheckModelState();
    updateModelBatchDeleteButton();
  }

  // 初始化事件委托（仅一次）
  initRedirectTableEventDelegation();

  if (redirectTableData.length === 0) {
    const emptyRow = TemplateEngine.render('tpl-redirect-empty', {
      message: window.t('channels.noModelConfig')
    });
    if (emptyRow) {
      tbody.innerHTML = '';
      tbody.appendChild(emptyRow);
    } else {
      // 降级：模板不存在时使用简单HTML
      tbody.innerHTML = `<tr><td colspan="4" style="padding: 20px; text-align: center; color: var(--neutral-500);">${window.t('channels.noModelConfig')}</td></tr>`;
    }
    syncChannelEditorTableSizing();
    return;
  }

  if (visibleIndices.length === 0) {
    tbody.innerHTML = `<tr><td colspan="4" style="padding: 20px; text-align: center; color: var(--neutral-500);">${window.t('channels.noMatchingModels')}</td></tr>`;
    syncChannelEditorTableSizing();
    return;
  }

  disposeRedirectRows = window.renderModelRows(document.getElementById('channelEditorMain'), tbody, visibleIndices.length, position => {
    const index = visibleIndices[position];
    const row = createRedirectRow(redirectTableData[index], index, position + 1);
    window.i18n?.translatePage?.(row);
    return row;
  });
  if (!filterOnly) syncChannelEditorTableSizing();
}

// ===== 模型多选删除相关函数 =====

/**
 * 切换单个模型的选中状态
 */
function toggleModelSelection(index, checked) {
  if (checked) {
    selectedModelIndices.add(index);
  } else {
    selectedModelIndices.delete(index);
  }
  updateModelBatchDeleteButton();
  updateSelectAllModelsCheckbox();
}

/**
 * 反选当前可见的模型；全选与全不选时互相切换
 */
function invertVisibleModelSelection() {
  const visibleIndices = getVisibleModelIndices();

  visibleIndices.forEach(index => {
    if (selectedModelIndices.has(index)) {
      selectedModelIndices.delete(index);
    } else {
      selectedModelIndices.add(index);
    }
  });

  renderRedirectTable();
}

/**
 * 更新批量删除按钮状态
 */
function updateModelBatchDeleteButton() {
  const deleteBtn = document.getElementById('batchDeleteModelsBtn');
  const lowercaseBtn = document.getElementById('batchLowercaseModelsBtn');
  const stripPrefixBtn = document.getElementById('batchStripModelSourcePrefixBtn');
  const count = selectedModelIndices.size;

  // 更新删除按钮
  if (deleteBtn) {
    const textSpan = deleteBtn.querySelector('span');
    if (count > 0) {
      deleteBtn.disabled = false;
      if (textSpan) textSpan.textContent = window.t('channels.deleteSelectedCount', { count });
      deleteBtn.style.cursor = 'pointer';
      deleteBtn.style.opacity = '1';
      deleteBtn.style.background = 'linear-gradient(135deg, var(--error-50) 0%, var(--error-200) 100%)';
      deleteBtn.style.borderColor = 'var(--error-300)';
      deleteBtn.style.color = 'var(--error-600)';
    } else {
      deleteBtn.disabled = true;
      if (textSpan) textSpan.textContent = window.t('channels.deleteSelected');
      deleteBtn.style.cursor = '';
      deleteBtn.style.opacity = '0.5';
      deleteBtn.style.background = '';
      deleteBtn.style.borderColor = '';
      deleteBtn.style.color = '';
    }
  }

  [
    [lowercaseBtn, 'channels.lowercaseSelected', 'channels.lowercaseSelectedCount'],
    [stripPrefixBtn, 'channels.stripSourcePrefixSelected', 'channels.stripSourcePrefixSelectedCount']
  ].forEach(([button, emptyLabel, countLabel]) => {
    if (!button) return;
    const textSpan = button.querySelector('span');
    button.disabled = count === 0;
    if (textSpan) {
      textSpan.textContent = count > 0 ? window.t(countLabel, { count }) : window.t(emptyLabel);
    }
    button.style.cursor = count > 0 ? 'pointer' : '';
    button.style.opacity = count > 0 ? '1' : '0.5';
    button.style.background = count > 0 ? 'linear-gradient(135deg, var(--primary-50) 0%, var(--primary-200) 100%)' : '';
    button.style.borderColor = count > 0 ? 'var(--primary-300)' : '';
    button.style.color = count > 0 ? 'var(--primary-600)' : '';
  });
}

function normalizeSelectedModels(options) {
  const count = selectedModelIndices.size;
  if (count === 0) return;

  let changedCount = 0;
  selectedModelIndices.forEach(index => {
    const current = redirectTableData[index];
    if (!current) return;
    const normalized = window.ModelEntryParser.normalizeModelEntry(current, options);
    if (!normalized) return;
    if (current.model === normalized.model && current.redirect_model === normalized.redirect_model) return;
    redirectTableData[index] = normalized;
    changedCount++;
  });

  selectedModelIndices.clear();
  updateModelBatchDeleteButton();
  renderRedirectTable();
  if (changedCount > 0) markChannelFormDirty();
}

function batchLowercaseSelectedModels() {
  normalizeSelectedModels({ lowercase_models: true });
}

function batchStripSelectedModelSourcePrefixes() {
  normalizeSelectedModels({ strip_model_source_prefix: true });
}

/**
 * @brief 根据全部匹配模型更新全选状态。
 * @param visibleIndices 筛选后的配置索引，包括窗口外的模型。
 */
function updateSelectAllModelsCheckbox(visibleIndices = getVisibleModelIndices()) {
  const checkbox = document.getElementById('selectAllModels');
  if (!checkbox) return;

  const visibleCount = visibleIndices.length;
  const selectedVisibleCount = visibleIndices.filter(i => selectedModelIndices.has(i)).length;

  if (visibleCount === 0) {
    checkbox.checked = false;
    checkbox.indeterminate = false;
  } else if (selectedVisibleCount === visibleCount) {
    checkbox.checked = true;
    checkbox.indeterminate = false;
  } else if (selectedVisibleCount > 0) {
    checkbox.checked = false;
    checkbox.indeterminate = true;
  } else {
    checkbox.checked = false;
    checkbox.indeterminate = false;
  }
}

/**
 * 批量删除选中的模型
 */
async function batchDeleteSelectedModels() {
  const count = selectedModelIndices.size;
  if (count === 0) return;

  if (!await window.showConfirm({ message: window.t('channels.confirmBatchDeleteModels', { count }), danger: true })) {
    return;
  }

  const tableContainer = document.querySelector('#redirectTableBody').closest('.inline-table-container');
  const scrollTop = tableContainer ? tableContainer.scrollTop : 0;

  deleteRedirectModelsAtIndices(Array.from(selectedModelIndices));
  updateModelBatchDeleteButton();

  renderRedirectTable();
  markChannelFormDirty();

  setTimeout(() => {
    if (tableContainer) {
      tableContainer.scrollTop = Math.min(scrollTop, tableContainer.scrollHeight - tableContainer.clientHeight);
    }
  }, 50);
}

function mergeModelRowsWithFetchedModels(currentRows, fetchedModels) {
  const existingModelKeys = new Set();
  const occupiedModelKeys = new Set();
  const fetchedIdentities = new Set();
  const rows = [];
  (currentRows || []).forEach(row => {
    const model = (row?.model || '').trim();
    if (!model) return;
    const redirectModel = (row?.redirect_model || '').trim();
    const modelKey = model.toLowerCase();
    const identity = `${modelKey}\u0000${(redirectModel || model).toLowerCase()}`;
    if (existingModelKeys.has(identity)) return;
    existingModelKeys.add(identity);
    occupiedModelKeys.add(modelKey);
    if (redirectModel) occupiedModelKeys.add(redirectModel.toLowerCase());
    rows.push({
      model,
      redirect_model: redirectModel,
      disabled: !!row?.disabled,
      ...rowPricingField(row?.pricing)
    });
  });

  let added = 0;
  for (const entry of fetchedModels || []) {
    const modelName = (typeof entry === 'string' ? entry : entry?.model || '').trim();
    if (!modelName) continue;

    const modelKey = modelName.toLowerCase();
    const fetchedRedirect = (typeof entry === 'object' && entry?.redirect_model)
      ? String(entry.redirect_model).trim()
      : modelName;
    const redirectKey = fetchedRedirect.toLowerCase();
    const identity = `${modelKey}\u0000${redirectKey}`;
    if (occupiedModelKeys.has(modelKey) || occupiedModelKeys.has(redirectKey) ||
        existingModelKeys.has(identity) || fetchedIdentities.has(identity)) continue;
    fetchedIdentities.add(identity);
    rows.push({
      model: modelName,
      redirect_model: fetchedRedirect,
      disabled: false
    });
    added++;
  }

  rows.sort((a, b) => a.model.localeCompare(b.model));

  return { rows, added, removed: 0 };
}

function areModelRowsEqual(left, right) {
  if ((left || []).length !== (right || []).length) return false;
  return (left || []).every((row, index) => {
    const other = right[index] || {};
    return (row.model || '') === (other.model || '') &&
      (row.redirect_model || '') === (other.redirect_model || '') &&
      !!row.disabled === !!other.disabled &&
      JSON.stringify(normalizeRowPricing(row.pricing)) === JSON.stringify(normalizeRowPricing(other.pricing));
  });
}

function normalizeDetectedModelNames(entries) {
  const seen = new Set();
  const names = [];
  for (const entry of Array.isArray(entries) ? entries : []) {
    for (const value of [entry?.model, entry?.redirect_model]) {
      const name = String(value || '').trim();
      const key = name.toLowerCase();
      if (!name || seen.has(key)) continue;
      seen.add(key);
      names.push(name);
    }
  }
  return names;
}

function routingModelNameForEditor(value) {
  const name = String(value || '').trim();
  const match = name.match(/^(.*?)\(([^()]*)\)$/);
  if (!match) return name;
  const suffix = match[2].trim().toLowerCase();
  if (!['none', 'auto', '-1', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max'].includes(suffix) &&
      !/^\d+$/.test(suffix)) return name;
  return match[1].trim() || name;
}

/**
 * @brief 批量解析冷却状态时只索引一次；精确模型名优先，其次是去后缀名称，同名取首个启用项。
 * @param rows 渠道模型配置。
 * @return 目标名到启用配置的索引。
 */
function indexEditorModelTargets(rows) {
  const targets = new Map();
  const enabled = rows.filter(row => !row.disabled);
  for (const row of enabled) {
    if (!targets.has(row.model)) targets.set(row.model, row);
  }
  for (const row of enabled) {
    const name = routingModelNameForEditor(row.model);
    if (!targets.has(name)) targets.set(name, row);
  }
  return targets;
}

/**
 * @brief 按编辑器的两级重定向规则解析上游模型。
 * @param modelRows 当前模型配置。
 * @param row 待解析的配置行。
 * @param targets 批量读取冷却状态时复用的启用目标索引。
 * @return 去除思考等级后缀后的模型名。
 */
function resolveEditorActualModel(modelRows, row, targets = null) {
  const redirect = String(row?.redirect_model || '').trim();
  if (!redirect) return routingModelNameForEditor(row?.model);
  const rows = Array.isArray(modelRows) ? modelRows : [];
  const next = targets ? targets.get(redirect) :
    rows.find(entry => !entry.disabled && entry.model === redirect) ||
    rows.find(entry => !entry.disabled && routingModelNameForEditor(entry.model) === redirect);
  return routingModelNameForEditor(next?.redirect_model || redirect);
}

// 与后端 resolveFinalUpstreamModel 同源：顶层 body.model 规则只改写非 Gemini 上游，Gemini 模型在 URL 路径里。
// protocols 对应后端 possibleUpstreamProtocols 对全部客户端协议的并集及顺序；无 body.model 规则时返回 null。
function editorUpstreamModelRewrite(customRules, urlConfigs, transformMode, authType) {
  let model;
  for (const rule of Array.isArray(customRules?.body) ? customRules.body : []) {
    const segments = String(rule?.path || '').trim().split('.').map(segment => segment.trim());
    if (segments.length !== 1 || segments[0] !== 'model') continue;
    if (rule.action === 'remove') model = '';
    else if (rule.action === 'override') model = typeof rule.value === 'string' ? rule.value.trim() : '';
  }
  if (model === undefined) return null;
  if (authType === 'system_one') return { model: routingModelNameForEditor(model), protocols: ['system_one'] };

  const urls = Array.isArray(urlConfigs) ? urlConfigs : [];
  const valid = ['openai', 'anthropic', 'codex', 'gemini'];
  const automatic = urls.some(url => !Array.isArray(url?.protocols) || url.protocols.length === 0);
  const supported = candidate => automatic || urls.some(url => url?.protocols?.includes(candidate));
  let protocols = valid.filter(supported);
  if (transformMode === 'local') {
    const explicit = [...new Set(urls.flatMap(url => url?.protocols || []))].filter(candidate => valid.includes(candidate));
    protocols = explicit.length > 0 ? explicit : ['anthropic', 'codex', 'openai', 'gemini'].filter(supported);
  }
  return { model: routingModelNameForEditor(model), protocols };
}

function currentEditorUpstreamModelRewrite() {
  return editorUpstreamModelRewrite(
    invokeChannelEditorAction('collectCustomRulesForSubmit'),
    getValidInlineURLConfigs(),
    getProtocolTransformMode(),
    typeof editingChannelAuthType === 'undefined' ? '' : editingChannelAuthType
  );
}

function editorFinalUpstreamModels(modelRows, row, rewrite) {
  const actualModel = resolveEditorActualModel(modelRows, row);
  if (!rewrite) return actualModel ? [actualModel] : [];
  const targets = [];
  for (const protocol of rewrite.protocols) {
    const target = protocol === 'gemini' ? actualModel : rewrite.model;
    if (target && !targets.some(name => name.toLowerCase() === target.toLowerCase())) targets.push(target);
  }
  return targets;
}

function detectedChannelModelScope(modelRows, entries, rewrite) {
  const detectedNames = normalizeDetectedModelNames(entries);
  const detected = new Set(detectedNames.map(name => routingModelNameForEditor(name).toLowerCase()));
  const matched = [];
  const seen = new Set();
  const actualModels = [];
  const seenActual = new Set();
  for (const row of Array.isArray(modelRows) ? modelRows : []) {
    const logicalModel = String(row?.model || '').trim();
    if (!logicalModel || logicalModel === '*') continue;
    for (const actualModel of editorFinalUpstreamModels(modelRows, row, rewrite)) {
      if (!detected.has(actualModel.toLowerCase())) continue;
      if (!seenActual.has(actualModel.toLowerCase())) {
        seenActual.add(actualModel.toLowerCase());
        actualModels.push(actualModel);
      }
      const key = logicalModel.toLowerCase();
      if (seen.has(key)) continue;
      seen.add(key);
      matched.push(logicalModel);
    }
  }
  return { allowedModels: matched, detectedModels: actualModels };
}

function proposeFetchedKeyModelScopes(keyRows, modelRows, keyModels, requestEntries, rewrite = null) {
  const originalRows = (Array.isArray(keyRows) ? keyRows : []).map(row => ({
    ...row,
    allowed_models: Array.isArray(row?.allowed_models) ? [...row.allowed_models] : [],
    ...(Array.isArray(row?.detected_models) && row.detected_models.length > 0
      ? { detected_models: [...row.detected_models] } : {})
  }));
  const rows = originalRows.map(row => ({
    ...row, allowed_models: [...row.allowed_models],
    ...(row.detected_models ? { detected_models: [...row.detected_models] } : {})
  }));
  const results = new Map(
    (Array.isArray(keyModels) ? keyModels : [])
      .filter(Boolean)
      .map(result => [Number(result.key_index), result])
  );
  let changedCount = 0;
  let matchedCount = 0;
  let unmatchedCount = 0;
  let failedCount = 0;
  for (const [requestIndex, requestEntry] of (Array.isArray(requestEntries) ? requestEntries : []).entries()) {
    const rowIndex = Number(requestEntry?.keyIndex);
    const row = rows[rowIndex];
    if (!row || String(row.api_key || '').trim() !== String(requestEntry?.apiKey || '').trim()) continue;

    const result = results.get(requestIndex);
    const setScope = (allowedModels, scopeEmpty, detectedModels) => {
      const current = (row.allowed_models || []).map(name => String(name).toLowerCase());
      const next = allowedModels.map(name => name.toLowerCase());
      const currentDetected = (row.detected_models || []).map(name => String(name).toLowerCase());
      const nextDetected = detectedModels.map(name => name.toLowerCase());
      const currentEmpty = row.model_scope_empty === true;
      if (current.length === next.length && current.every((name, index) => name === next[index]) &&
          currentDetected.length === nextDetected.length &&
          currentDetected.every((name, index) => name === nextDetected[index]) && currentEmpty === scopeEmpty &&
          row.model_scope_auto === true) {
        return;
      }
      row.allowed_models = allowedModels;
      row.model_scope_auto = true;
      if (detectedModels.length > 0) row.detected_models = detectedModels;
      else delete row.detected_models;
      if (scopeEmpty) row.model_scope_empty = true;
      else delete row.model_scope_empty;
      changedCount++;
    };

    // 探测失败（429、超时等）不代表模型范围变化，与后端一致保持原范围。
    if (!result || result.error) {
      failedCount++;
      continue;
    }
    if (!Array.isArray(result.models) || result.models.length === 0) {
      unmatchedCount++;
      setScope([], true, []);
      continue;
    }

    const { allowedModels, detectedModels } = detectedChannelModelScope(modelRows, result.models, rewrite);
    if (allowedModels.length === 0) {
      unmatchedCount++;
      setScope([], true, detectedModels);
      continue;
    }
    matchedCount++;
    setScope(allowedModels, false, detectedModels);
  }
  const complete = matchedCount === (Array.isArray(requestEntries) ? requestEntries.length : 0);
  return {
    rows,
    changedCount,
    matchedCount,
    unmatchedCount,
    failedCount,
    complete
  };
}

function quickAddFieldKind(name) {
  const normalized = String(name || '').trim().toLowerCase();
  const compact = normalized.replace(/[^a-z0-9密钥]/g, '');
  if (compact.includes('url') || compact.includes('endpoint') || compact.endsWith('apibase')) {
    return 'url';
  }
  if (compact.includes('apikey') || compact === 'key' || compact.endsWith('key') ||
      compact.includes('token') || compact.includes('secret') || compact.includes('密钥')) {
    return 'apiKey';
  }
  return '';
}

function cleanQuickAddValue(value) {
  let cleaned = String(value || '').trim();
  cleaned = cleaned.replace(/^[`'\"]+/, '').replace(/[`'\";,]+$/, '').trim();
  return cleaned;
}

function collectQuickAddJSONFields(value, fields) {
  if (!value || typeof value !== 'object') return;
  for (const [name, child] of Object.entries(value)) {
    const kind = quickAddFieldKind(name);
    if (kind && (typeof child === 'string' || typeof child === 'number')) {
      const cleaned = cleanQuickAddValue(child);
      if (cleaned) fields[kind].push(cleaned);
    }
    if (child && typeof child === 'object') collectQuickAddJSONFields(child, fields);
  }
}

function normalizeQuickAddURL(value) {
  const candidate = cleanQuickAddValue(value);
  let parsed;
  try {
    parsed = new URL(candidate);
  } catch (_error) {
    const error = new Error('invalid URL');
    error.code = 'url_invalid';
    throw error;
  }

  if (!['http:', 'https:'].includes(parsed.protocol) || !parsed.host ||
      parsed.username || parsed.password || parsed.search || parsed.hash) {
    const error = new Error('invalid URL');
    error.code = 'url_invalid';
    throw error;
  }

  let path = parsed.pathname.replace(/\/+$/, '');
  const versionPathIndex = path.toLowerCase().indexOf('/v1');
  if (versionPathIndex >= 0) path = path.slice(0, versionPathIndex);
  return `${parsed.protocol}//${parsed.host}${path}`;
}

function parseQuickAddChannelInfo(input) {
  const text = String(input || '').trim();
  if (!text) {
    const error = new Error('connection info is required');
    error.code = 'input_required';
    throw error;
  }

  const fields = { url: [], apiKey: [] };
  try {
    collectQuickAddJSONFields(JSON.parse(text), fields);
  } catch (_error) {
    // 普通文本不是 JSON；继续按环境变量、标签文本解析。
  }

  for (const line of text.split(/\r?\n/)) {
    const assignment = line.match(/^\s*(?:export\s+|set\s+)?([^:=]+?)\s*[:=]\s*(.+?)\s*$/i);
    if (!assignment) continue;
    const kind = quickAddFieldKind(assignment[1]);
    if (!kind) continue;
    const value = cleanQuickAddValue(assignment[2]);
    if (value) fields[kind].push(value);
  }

  const urlMatch = text.match(/https?:\/\/[^\s\"'`<>\uff0c\uff1b]+/i);
  if (urlMatch) fields.url.unshift(cleanQuickAddValue(urlMatch[0].replace(/[).]+$/, '')));

  if (fields.apiKey.length === 0) {
    const labeledKey = text.match(/(?:api[\s_-]*key|token|secret|\u5bc6\u94a5)\s*[:=]\s*(?:\"([^\"]+)\"|'([^']+)'|([^\s,;\]}]+))/i);
    const bearerKey = text.match(/\bbearer\s+([^\s\"',;]+)/i);
    const key = labeledKey
      ? (labeledKey[1] || labeledKey[2] || labeledKey[3])
      : bearerKey?.[1];
    if (key) fields.apiKey.push(cleanQuickAddValue(key));
  }

  if (fields.apiKey.length === 0) {
    const bareCandidates = text.split(/\r?\n/)
      .map(cleanQuickAddValue)
      .filter(value => value && !value.includes('://') && !/\s/.test(value) && value.length >= 8);
    if (bareCandidates.length === 1) fields.apiKey.push(bareCandidates[0]);
  }

  if (fields.url.length === 0) {
    const error = new Error('URL not found');
    error.code = 'url_missing';
    throw error;
  }
  if (fields.apiKey.length === 0) {
    const error = new Error('API key not found');
    error.code = 'key_missing';
    throw error;
  }

  return {
    url: normalizeQuickAddURL(fields.url[0]),
    apiKey: fields.apiKey[0]
  };
}

async function discoverQuickAddChannelSetup(input, request = fetchAPIWithAuth, options = {}) {
  const parsed = parseQuickAddChannelInfo(input);
  const lowercaseModels = options?.lowercaseModels === true;
  const stripModelSourcePrefix = options?.stripModelSourcePrefix === true;
  const failures = [];
  let response;
  for (const protocol of ['openai', 'anthropic']) {
    try {
      const candidate = await request('/admin/channels/models/fetch', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          urls: [{ url: parsed.url, exact: false, protocols: [] }],
          protocol,
          api_keys: [parsed.apiKey],
          lowercase_models: lowercaseModels,
          strip_model_source_prefix: stripModelSourcePrefix
        })
      });
      if (candidate?.success) {
        response = candidate;
        break;
      }
      failures.push(`${protocol}: ${candidate?.error || 'model discovery failed'}`);
    } catch (error) {
      failures.push(`${protocol}: ${error?.message || 'model discovery failed'}`);
    }
  }
  if (!response) throw new Error(failures.join('; '));

  const replacement = mergeModelRowsWithFetchedModels([], response.data?.models || []);
  if (replacement.rows.length === 0) {
    const error = new Error('model list is empty');
    error.code = 'models_missing';
    throw error;
  }

  return {
    // Models API 成功不能证明聊天请求协议；保持自动能力探测。
    url: { url: parsed.url, exact: false, protocols: [] },
    key: { api_key: parsed.apiKey, note: '' },
    models: replacement.rows
  };
}

function applyQuickAddChannelSetup(setup) {
  const channelNameInput = document.getElementById('channelName');
  if (channelNameInput && !channelNameInput.value.trim()) {
    channelNameInput.value = new URL(setup.url.url).host;
  }

  setInlineURLTableData([setup.url]);
  setInlineKeyTableDataFromAPI([setup.key]);
  currentChannelKeyCooldowns = [];
  selectedKeyIndices.clear();
  renderInlineKeyTable();

  redirectTableData = setup.models.map(row => ({
    model: row.model || '',
    redirect_model: row.redirect_model || '',
    disabled: !!row.disabled,
    ...rowPricingField(row.pricing)
  }));
  selectedModelIndices.clear();
  updateModelBatchDeleteButton();
  renderRedirectTable();
  syncScheduledCheckModelState();
  markChannelFormDirty();
  scheduleChannelEditorTableSizingSync();
}

function setQuickAddChannelError(message = '') {
  const input = document.getElementById('quickAddChannelInput');
  const error = document.getElementById('quickAddChannelError');
  if (!input || !error) return;

  const hasError = Boolean(message);
  input.setAttribute('aria-invalid', hasError ? 'true' : 'false');
  error.textContent = message;
  error.hidden = !hasError;
}

function setQuickAddChannelBusy(busy) {
  const input = document.getElementById('quickAddChannelInput');
  const lowercaseModels = document.getElementById('quickAddLowercaseModels');
  const stripModelSourcePrefix = document.getElementById('quickAddStripModelSourcePrefix');
  const button = document.getElementById('quickAddChannelConfirmBtn');
  const status = document.getElementById('quickAddChannelStatus');
  if (input) input.disabled = busy;
  if (lowercaseModels) lowercaseModels.disabled = busy;
  if (stripModelSourcePrefix) stripModelSourcePrefix.disabled = busy;
  if (button) {
    button.disabled = busy;
    if (busy) button.setAttribute('aria-busy', 'true');
    else button.removeAttribute('aria-busy');
  }
  if (status) status.textContent = busy ? window.t('channels.quickAdd.checking') : '';
}

function quickAddChannelErrorMessage(error) {
  const keys = {
    input_required: 'channels.quickAdd.inputRequired',
    url_missing: 'channels.quickAdd.urlMissing',
    key_missing: 'channels.quickAdd.keyMissing',
    url_invalid: 'channels.quickAdd.urlInvalid',
    models_missing: 'channels.quickAdd.modelsMissing'
  };
  if (error?.code && keys[error.code]) return window.t(keys[error.code]);
  return window.t('channels.quickAdd.failed', { error: error?.message || window.t('common.unknown') });
}

function openQuickAddChannelModal(trigger) {
  const modal = document.getElementById('quickAddChannelModal');
  const input = document.getElementById('quickAddChannelInput');
  if (!modal || !input) return false;

  quickAddChannelRequestVersion++;
  quickAddChannelTrigger = trigger || document.activeElement;
  syncModelNormalizationOptions();
  input.value = '';
  setQuickAddChannelError();
  setQuickAddChannelBusy(false);
  document.getElementById('channelModal')?.setAttribute('inert', '');
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  input.focus();
  return true;
}

function closeQuickAddChannelModal() {
  const modal = document.getElementById('quickAddChannelModal');
  if (!modal) return;

  quickAddChannelRequestVersion++;
  setQuickAddChannelBusy(false);
  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.getElementById('channelModal')?.removeAttribute('inert');
  quickAddChannelTrigger?.focus?.();
  quickAddChannelTrigger = null;
}

async function confirmQuickAddChannel() {
  const input = document.getElementById('quickAddChannelInput');
  if (!input || input.disabled) return false;

  const requestVersion = ++quickAddChannelRequestVersion;
  setQuickAddChannelError();
  setQuickAddChannelBusy(true);
  try {
    const setup = await discoverQuickAddChannelSetup(
      input.value,
      fetchAPIWithAuth,
      modelNormalizationOptionsForRequest()
    );
    if (requestVersion !== quickAddChannelRequestVersion) return false;

    applyQuickAddChannelSetup(setup);
    const modelCount = setup.models.length;
    closeQuickAddChannelModal();
    if (window.showSuccess) {
      window.showSuccess(window.t('channels.quickAdd.success', { count: modelCount }));
    }
    return true;
  } catch (error) {
    if (requestVersion !== quickAddChannelRequestVersion) return false;
    setQuickAddChannelBusy(false);
    setQuickAddChannelError(quickAddChannelErrorMessage(error));
    input.focus();
    return false;
  }
}

function initQuickAddChannelModalEvents() {
  const modal = document.getElementById('quickAddChannelModal');
  const form = document.getElementById('quickAddChannelForm');
  if (!modal || !form || modal.dataset.bound) return;

  modal.addEventListener('click', event => {
    if (event.target === modal) closeQuickAddChannelModal();
  });
  form.addEventListener('submit', event => {
    event.preventDefault();
    confirmQuickAddChannel();
  });
  document.addEventListener('keydown', event => {
    if (!modal.classList.contains('show')) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      closeQuickAddChannelModal();
      return;
    }
    if (event.key === 'Enter' && (event.ctrlKey || event.metaKey)) {
      event.preventDefault();
      confirmQuickAddChannel();
      return;
    }
    if (event.key !== 'Tab') return;

    const focusable = Array.from(modal.querySelectorAll('button:not([disabled]), input:not([disabled]), textarea:not([disabled])'));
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

// 单 Key 渠道不把模型范围写到 Key 上——唯一 Key 没有分流需求,限制只会误伤;多 Key 渠道一律弹确认框,确认后才应用。
async function fetchedKeyModelApplyAccepted(changedCount, isSingleKeyChannel) {
  if (isSingleKeyChannel) return false;
  return window.showConfirm(window.t('channels.applyFetchedKeyModelsConfirm', { count: changedCount }));
}

/**
 * @brief 根据当前渠道认证能力发现模型并更新模型编辑区。
 * @param markDirty 解构选项：是否将模型变化标记为未保存，默认 true。
 * @return Promise<void>：模型已更新或错误已在界面反馈。
 * @note 普通 Key 渠道携带当前未保存的请求改写规则；已有凭证渠道通过后端发现模型，不从合成 Key 读取认证材料。
 */
async function fetchModelsFromAPI({ markDirty = true } = {}) {
  let endpoint;
  let fetchOptions;
  let modelFetchEntries = [];
  let skippedKeyCount = 0;
  if (isCredentialChannelAuthType(editingChannelAuthType)) {
    if (!editingChannelId) {
      window.showError(window.t('channels.saveBeforeModelTest'));
      return;
    }
    endpoint = `/admin/channels/${editingChannelId}/models/fetch`;
  } else {
    const urls = getValidInlineURLConfigs();
    const channelUrl = urls[0]?.url || '';
    const keyRows = getInlineKeyRows();
    modelFetchEntries = selectModelFetchKeyEntries(keyRows, currentChannelKeyCooldowns, true, true);
    const availableKeys = modelFetchEntries.map(entry => entry.apiKey);
    skippedKeyCount = Math.max(
      0,
      countConfiguredInlineKeys(keyRows) - modelFetchEntries.length
    );

    if (!channelUrl) {
      window.showError(window.t('channels.fillApiUrlFirst'));
      return;
    }

    if (availableKeys.length === 0) {
      // OpenCode 官方模型目录无需认证，没有可用 Key 时用占位 Key public。
      if (!isOpenCodeChannel({ auth_type: editingChannelAuthType, urls })) {
        window.showError(window.t('channels.addAtLeastOneEnabledKey'));
        return;
      }
      availableKeys.push('public');
    }

    endpoint = '/admin/channels/models/fetch';
    const proxyURL = String(document.getElementById?.('channelProxyURL')?.value || '').trim();
    fetchOptions = {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({
        urls,
        api_keys: availableKeys,
        per_key: true,
        auth_type: editingChannelAuthType,
        custom_request_rules: invokeChannelEditorAction('collectCustomRulesForSubmit') || null,
        ...(proxyURL ? { proxy_url: proxyURL } : {})
      })
    };
  }

  const session = channelEditorSession;
  try {
    const response = await fetchAPIWithAuth(endpoint, fetchOptions);
    if (session !== channelEditorSession) return;
    if (!response.success) throw new Error(response.error || window.t('channels.fetchModelsFailed', { error: '' }));
    const data = response.data || {};
    const keyModels = Array.isArray(data.key_models) ? data.key_models : [];
    const failedKeyCount = keyModels.filter(result => result?.error).length;
    let unmatchedKeyCount = 0;

    if (!data.models || data.models.length === 0) {
      const firstKeyError = keyModels.find(result => result?.error)?.error;
      throw new Error(firstKeyError || window.t('channels.noModelsFromApi'));
    }

    const previousRows = redirectTableData.map(row => ({
      model: row.model || '',
      redirect_model: row.redirect_model || '',
      disabled: !!row.disabled,
      ...rowPricingField(row.pricing)
    }));
    const replacement = mergeModelRowsWithFetchedModels(redirectTableData, data.models);
    if (replacement.rows.length === 0) {
      throw new Error(window.t('channels.noModelsFromApi'));
    }

    redirectTableData = replacement.rows;
    selectedModelIndices.clear();
    updateModelBatchDeleteButton();

    renderRedirectTable();
    if (markDirty && !areModelRowsEqual(previousRows, redirectTableData)) markChannelFormDirty();

    if (modelFetchEntries.length > 0) {
      const scopeProposal = proposeFetchedKeyModelScopes(
        getInlineKeyRows(),
        redirectTableData,
        keyModels,
        modelFetchEntries,
        currentEditorUpstreamModelRewrite()
      );
      const shouldApply = scopeProposal.changedCount > 0 &&
        await fetchedKeyModelApplyAccepted(scopeProposal.changedCount, countConfiguredInlineKeys(getInlineKeyRows()) === 1);
      if (shouldApply && scopeProposal.changedCount > 0) {
        inlineKeyTableData = scopeProposal.rows;
        renderInlineKeyTable();
        markChannelFormDirty();
        if (window.showSuccess) {
          window.showSuccess(window.t('channels.appliedFetchedKeyModels', { count: scopeProposal.changedCount }));
        }
      }
      unmatchedKeyCount = scopeProposal.unmatchedCount;
    }

    const source = data.source === 'api' ? window.t('channels.fetchModelsSource.api') : window.t('channels.fetchModelsSource.predefined');
    window.showSuccess(window.t('channels.fetchModelsSuccess', { source, total: redirectTableData.length, added: replacement.added }));

    const warnings = [];
    if (failedKeyCount > 0) {
      warnings.push(window.t('channels.fetchModelsPartialFailed', { failed: failedKeyCount }));
    }
    if (skippedKeyCount > 0) {
      warnings.push(window.t('channels.fetchModelsSkippedKeys', { count: skippedKeyCount }));
    }
    if (unmatchedKeyCount > 0) {
      warnings.push(window.t('channels.fetchModelsUnmatchedKeys', { count: unmatchedKeyCount }));
    }
    if (warnings.length > 0) {
      window.showWarning(warnings.join(' '));
    }

  } catch (error) {
    if (session !== channelEditorSession) return;
    console.error('Fetch models failed', error);

    window.showError(window.t('channels.fetchModelsFailed', { error: error.message }));
  }
}

function setFetchKeyRatePending(button, pending) {
  if (!button) return;
  button.disabled = pending;
  if (pending) button.setAttribute('aria-busy', 'true');
  else button.removeAttribute('aria-busy');
  const label = button.querySelector('span');
  if (label) {
    label.textContent = window.t(pending ? 'channels.fetchRateLoading' : 'channels.fetchRate');
  }
}

function showKeyRateError(code) {
  const knownCodes = new Set([
    'authentication_error',
    'permission_error',
    'not_supported',
    'timeout',
    'invalid_response'
  ]);
  const errorCode = knownCodes.has(code) ? code : 'default';
  const message = window.t(`channels.fetchRateError.${errorCode}`);
  window.showError(message);
}

async function fetchKeyRate(keyIndex, actionBtn) {
  const rateConfig = typeof window.getManagementAccountRateConfig === 'function'
    ? window.getManagementAccountRateConfig()
    : null;
  if (!rateConfig) {
    showKeyRateError('not_supported');
    return;
  }

  const baseURL = String(rateConfig.base_url || '').trim();
  const apiKey = getInlineKeyValue(keyIndex);

  if (!baseURL) {
    window.showError(window.t('channels.fillApiUrlFirst'));
    return;
  }
  if (!apiKey) {
    window.showError(window.t('channels.addAtLeastOneEnabledKey'));
    return;
  }
  if (rateConfig.profile === 'new_api' && !rateConfig.access_token) {
    showKeyRateError('authentication_error');
    return;
  }

  setFetchKeyRatePending(actionBtn, true);
  try {
    const payload = {
      profile: rateConfig.profile,
      base_url: baseURL,
      api_key: apiKey
    };
    if (rateConfig.profile === 'new_api') {
      payload.access_token = rateConfig.access_token;
      if (Number.isInteger(rateConfig.user_id) && rateConfig.user_id > 0) {
        payload.user_id = rateConfig.user_id;
      }
    }
    const response = await fetchAPIWithAuth('/admin/channels/billing/fetch', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload)
    });
    if (!response.success) {
      showKeyRateError(response.data?.code);
      return;
    }

    const rate = response.data?.effective_rate_multiplier;
    if (typeof rate !== 'number' || !Number.isFinite(rate) || rate < 0) {
      showKeyRateError('invalid_response');
      return;
    }

    // 写回触发行：输入框显示 + 表格数据同步（内部比对后按需标记表单脏）。
    const rateText = String(rate);
    const input = document.querySelector(`.inline-key-multiplier-input[data-index="${keyIndex}"]`);
    if (input) input.value = rateText;
    updateInlineKeyCostMultiplier(keyIndex, rateText);

    const message = window.t('channels.fetchRateSuccess', { rate: rateText });
    window.showSuccess(message);
  } catch (error) {
    console.error('Fetch key rate failed', error);
    showKeyRateError('default');
  } finally {
    setFetchKeyRatePending(actionBtn, false);
  }
}

// 常用模型配置
const COMMON_MODELS = {
  anthropic: [
    'claude-haiku-4-5-20251001',
    'claude-opus-4-8',
    'claude-opus-5',
    'claude-opus-5-5',
    'claude-opus-5-6',
    'claude-fable-5-1',
    'claude-sonnet-5-6',
    'claude-sonnet-5-5',
    'claude-sonnet-5',
    'claude-sonnet-4-6',
  ],
  codex: [
    'gpt-6.3-astra',
    'gpt-6.2-sol',
    'gpt-6.2-astra',
    'gpt-6.1-sol',
    'gpt-6-astra',
    'gpt-6-luna',
    'gpt-5.6-sol',
    'gpt-5.6-luna',
    'gpt-5.6-terra'
  ],
  gemini: [
    'gemini-3.6-flash',
    'gemini-3.5-flash',
    'gemini-2.5-pro',
    'gemini-3.1-flash-lite',
    'gemini-3.1-pro'
  ]
};

let commonModelsTrigger = null;

function getCommonModelsModalCheckboxes() {
  return Array.from(document.querySelectorAll('#commonModelsModal input[name="commonModelType"]'));
}

function openCommonModelsModal(trigger) {
  const modal = document.getElementById('commonModelsModal');
  if (!modal) return false;

  commonModelsTrigger = trigger || document.activeElement;
  const configuredProtocols = new Set(
    getValidInlineURLConfigs().flatMap(entry => Array.isArray(entry.protocols) ? entry.protocols : [])
  );
  const checkboxes = getCommonModelsModalCheckboxes();
  checkboxes.forEach(checkbox => {
    checkbox.checked = configuredProtocols.size > 0
      ? configuredProtocols.has(checkbox.value)
      : checkbox.value === 'anthropic';
  });

  document.getElementById('channelModal')?.setAttribute('inert', '');
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  (checkboxes.find(checkbox => checkbox.checked) || checkboxes[0])?.focus();
  return true;
}

function closeCommonModelsModal() {
  const modal = document.getElementById('commonModelsModal');
  if (!modal) return;

  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.getElementById('channelModal')?.removeAttribute('inert');
  if (commonModelsTrigger && typeof commonModelsTrigger.focus === 'function') {
    commonModelsTrigger.focus();
  }
  commonModelsTrigger = null;
}

function getSelectedCommonModelTypes() {
  return getCommonModelsModalCheckboxes()
    .filter(checkbox => checkbox.checked)
    .map(checkbox => checkbox.value);
}

function initCommonModelsModalEvents() {
  const modal = document.getElementById('commonModelsModal');
  if (!modal || modal.dataset.bound) return;

  modal.addEventListener('click', event => {
    if (event.target === modal) closeCommonModelsModal();
  });
  document.addEventListener('keydown', event => {
    if (!modal.classList.contains('show')) return;
    if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      closeCommonModelsModal();
      return;
    }
    if (event.key !== 'Tab') return;

    const focusable = Array.from(modal.querySelectorAll('button:not([disabled]), input:not([disabled])'));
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

function addCommonModelsToRows(rows, protocols) {
  const selectedProtocols = Array.from(new Set(
    (Array.isArray(protocols) ? protocols : [])
      .map(protocol => String(protocol || '').trim().toLowerCase())
      .filter(protocol => COMMON_MODELS[protocol])
  ));
  const commonModels = selectedProtocols.flatMap(protocol => COMMON_MODELS[protocol]);
  if (commonModels.length === 0) return { addedCount: 0, hasSupportedTypes: false };

  const existingModels = new Set(
    rows
      .map(r => (r.model || '').trim().toLowerCase())
      .filter(Boolean)
  );

  let addedCount = 0;
  for (const modelName of commonModels) {
    const modelKey = modelName.toLowerCase();
    if (!existingModels.has(modelKey)) {
      rows.push({ model: modelName, redirect_model: '' });
      existingModels.add(modelKey);
      addedCount++;
    }
  }
  return { addedCount, hasSupportedTypes: true };
}

function addCommonModels(protocols) {
  const result = addCommonModelsToRows(redirectTableData, protocols);
  if (!result.hasSupportedTypes) {
    window.showWarning(window.t('channels.selectCommonModelType'));
    return 0;
  }

  renderRedirectTable();
  if (result.addedCount > 0) markChannelFormDirty();

  if (window.showSuccess) {
    window.showSuccess(window.t('channels.addedCommonModels', { count: result.addedCount }));
  }
  return result.addedCount;
}

function confirmCommonModelsSelection() {
  const selectedTypes = getSelectedCommonModelTypes();
  if (selectedTypes.length === 0) {
    window.showWarning(window.t('channels.selectCommonModelType'));
    getCommonModelsModalCheckboxes()[0]?.focus();
    return false;
  }

  addCommonModels(selectedTypes);
  closeCommonModelsModal();
  return true;
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = {
    handleChannelUpdateSuccess,
    addCommonModels,
    fetchedKeyModelApplyAccepted,
    addCommonModelsToRows,
    applyChannelManagementPayload,
    applyQuickAddChannelSetup,
    batchClearSelectedChannelCooldowns,
    batchRefreshSelectedChannelsMerge,
    batchSetSelectedChannelsPriority,
    batchSetSelectedChannelsWeight,
    batchSetSelectedChannelsDailyCostLimit,
    batchSetSelectedChannelsCostMultiplier,
    batchSetSelectedChannelsMaxConcurrency,
    batchSetSelectedChannelsProtocolMode,
    batchSetSelectedChannelsRPMLimit,
    collectModelsForSubmit,
    confirmModelImport,
    detectChannelWebsocketSupport,
    deleteRedirectModelsAtIndices,
    discoverQuickAddChannelSetup,
    editChannel,
    copyChannel,
    exportChannelModels,
    fetchModelsFromAPI,
    fetchKeyRate,
    filterModelsByKeyword,
    getModelsForExport,
    initModelNormalizationOptions,
    mergeModelRowsWithFetchedModels,
    areModelRowsEqual,
    openBatchModelImportModal,
    parseQuickAddChannelInfo,
    proposeFetchedKeyModelScopes,
    editorUpstreamModelRewrite,
    currentEditorUpstreamModelRewrite,
    editorFinalUpstreamModels,
    saveChannel,
    showAddModal,
    closeModal,
    openOpenCodeChannelDialog,
    closeOpenCodeChannelDialog,
    continueOpenCodeChannel,
    openDecisionChannelDialog,
    closeDecisionChannelDialog,
    continueDecisionChannel,
    testRedirectModel,
    toggleModelDisabledState
  };
}
