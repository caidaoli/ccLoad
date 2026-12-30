// 系统设置页面
const t = window.t;

let originalSettings = {}; // 保存原始值用于比较
let settingDefinitions = new Map();
let runtimeMetricsLoading = false;
let runtimeMetricsPreviousFocus = null;
let runtimeMetricsRefreshTimer = null;
const RUNTIME_METRICS_REFRESH_MS = 3000;
let globalCooldownRulesPreviousFocus = null;
let multimodalFallbackPreviousFocus = null;
let multimodalFallbackDraft = [];
let multimodalFallbackModelOptions = null;
let customPricingPreviousFocus = null;
let customPricingDraft = [];
let customPricingModelFilter = '';
// 系统分层定价模型的 ID 集合（在草稿内的任何位置都不允许保存）。
// 只存 ID 而非 DOM 状态，重渲染后依然有效。
const customPricingTieredModels = new Set();

const globalCooldownRulesSettingKey = 'global_cooldown_detection_rules';
const modelMultimodalFallbackSettingKey = 'model_multimodal_fallback';
const modelCustomPricingSettingKey = 'model_custom_pricing';
// 与后端 hotReloadedSettingKeys 保持一致：保存内容全是这些项时热生效，含其他设置则保存后进程重启。
const hotReloadSettingKeys = new Set([modelMultimodalFallbackSettingKey, modelCustomPricingSettingKey, 'reasoning_auto', 'privacy_redaction']);
const maxMultimodalFallbackMappings = 64;
const maxCustomPricingBytes = 1024 * 1024;
const maxCustomPricingModels = 512;
const customPricingBasicFields = ['input_price', 'output_price', 'cache_read_price', 'cache_write_price', 'cache_write_12h_price'];
const customPricingHighContextFields = ['input_price_high', 'output_price_high', 'cache_read_price_high', 'cache_write_price_high', 'cache_write_12h_price_high'];
// 后端契约只接受显式列出的字段；系统价格里仅供内部使用的字段（分层表、
// 缓存读计入分档、图像费率）在预填时必须剔除，否则保存会被拒绝。
const customPricingContractFields = new Set([
  ...customPricingBasicFields, ...customPricingHighContextFields
]);

function projectCustomPricingDefaults(pricing) {
  const projected = {};
  for (const field of customPricingContractFields) {
    if (pricing && Object.prototype.hasOwnProperty.call(pricing, field)) projected[field] = pricing[field];
  }
  return projected;
}

/**
 * @brief 以 MiB 编辑、以整数字节持久化的设置键
 */
const byteSettingKeys = new Set([
  'max_body_bytes',
  'max_image_body_bytes',
  'request_body_memory_budget_bytes',
  'responses_ws_max_transcript_bytes'
]);
const oauthBaseURLSettingKeys = new Set([
  'codex_base_url',
  'xai_base_url',
  'antigravity_url',
  'anthropic_base_url'
]);
const oauthBaseURLPlaceholders = new Map([
  ['CODEX_BASE_URL', 'https://chatgpt.com/backend-api/codex/responses'],
  ['XAI_BASE_URL', 'https://cli-chat-proxy.grok.com/v1'],
  ['ANTIGRAVITY_URL', 'https://daily-cloudcode-pa.googleapis.com'],
  ['ANTHROPIC_BASE_URL', 'https://api.anthropic.com']
]);
const bytesPerMiB = 1024 * 1024;
const maxDurationSeconds = 9223372036;
const maxDurationMinutes = 153722867;
const maxDurationHours = 2562047;

const selectSettingOptions = new Map([
  ['auto_update_channel', [
    { value: 'stable', labelKey: 'settings.updateChannel.stable' },
    { value: 'preview', labelKey: 'settings.updateChannel.preview' }
  ]],
  ['channel_stats_range', [
    { value: 'today', labelKey: 'index.timeRange.today' },
    { value: 'yesterday', labelKey: 'index.timeRange.yesterday' },
    { value: 'day_before_yesterday', labelKey: 'index.timeRange.dayBeforeYesterday' },
    { value: 'this_week', labelKey: 'index.timeRange.thisWeek' },
    { value: 'last_week', labelKey: 'index.timeRange.lastWeek' },
    { value: 'this_month', labelKey: 'index.timeRange.thisMonth' },
    { value: 'last_month', labelKey: 'index.timeRange.lastMonth' }
  ]],
  ['log_channel_click_action', [
    { value: 'edit', labelKey: 'settings.logChannelClickAction.edit' },
    { value: 'navigate', labelKey: 'settings.logChannelClickAction.navigate' }
  ]]
]);

/**
 * @brief 数值设置在编辑单位下的取值范围
 */
const numericSettingConstraints = new Map([
  ['max_key_retries', { min: 1 }],
  ['max_concurrency', { min: 1 }],
  ['max_body_bytes', { min: 1 / bytesPerMiB }],
  ['max_image_body_bytes', { min: 1 / bytesPerMiB }],
  ['request_body_memory_budget_bytes', { min: 1 / bytesPerMiB }],
  ['http_read_timeout_seconds', { min: 0, max: maxDurationSeconds }],
  ['log_retention_days', { min: -1, max: 365 }],
  ['cooldown_auth_seconds', { min: 1, max: maxDurationSeconds }],
  ['cooldown_server_seconds', { min: 1, max: maxDurationSeconds }],
  ['cooldown_timeout_seconds', { min: 1, max: maxDurationSeconds }],
  ['cooldown_rate_limit_seconds', { min: 1, max: maxDurationSeconds }],
  ['cooldown_min_seconds', { min: 1, max: maxDurationSeconds }],
  ['cooldown_max_seconds', { min: 1, max: maxDurationSeconds }],
  ['model_catalog_sync_interval_hours', { min: 0, max: maxDurationHours }],
  ['auto_update_interval_hours', { min: 0, max: maxDurationHours }],
  ['success_rate_penalty_weight', { min: 0 }],
  ['health_score_window_minutes', { min: 1, max: maxDurationMinutes }],
  ['health_score_update_interval', { min: 1, max: maxDurationSeconds }],
  ['health_min_confident_sample', { min: 1 }],
  ['ttfb_penalty_weight', { min: 0 }],
  ['ttfb_max_slow_ratio', { min: 0 }],
  ['ttfb_min_confident_sample', { min: 1 }],
  ['debug_log_retention_minutes', { min: 1, max: 1440 }],
  ['auto_refresh_interval_seconds', { min: 0, max: maxDurationSeconds }],
  ['responses_ws_max_sessions', { min: 0 }],
  ['responses_ws_session_ttl_minutes', { min: 0, max: maxDurationMinutes }],
  ['responses_ws_max_transcript_bytes', { min: 0 }],
  ['responses_ws_max_connections', { min: 0 }],
  ['responses_ws_max_connections_per_token', { min: 0 }]
]);

function settingValueForDisplay(key, value) {
  const normalizedValue = String(value ?? '');
  // 持久化 JSON 的格式与编辑器序列化不同，统一成编辑器形式避免误判为已修改。
  if (key === 'reasoning_auto' && !validateReasoningAuto(normalizedValue)) return formatReasoningAuto(parseReasoningAuto(normalizedValue));
  if (key === 'privacy_redaction' && !validatePrivacyRedaction(normalizedValue)) return formatPrivacyRedaction(parsePrivacyRedaction(normalizedValue));
  if (!byteSettingKeys.has(key)) return normalizedValue;

  const bytes = Number(normalizedValue);
  return Number.isFinite(bytes) ? String(bytes / bytesPerMiB) : normalizedValue;
}

function settingValueForStorage(key, value) {
  const normalizedValue = String(value ?? '');
  if (!byteSettingKeys.has(key)) return normalizedValue;

  const mebibytes = Number(normalizedValue);
  const bytes = Math.round(mebibytes * bytesPerMiB);
  return Number.isFinite(bytes) ? String(bytes) : normalizedValue;
}

function numericConstraintFor(setting) {
  const configured = numericSettingConstraints.get(setting.key);
  if (configured) return configured;
  if (setting.value_type === 'duration') return { min: 0, max: maxDurationSeconds };
  return null;
}

function numericInputAttributes(setting) {
  const constraint = numericConstraintFor(setting);
  const attributes = ['required'];
  if (constraint?.min !== undefined) attributes.push(`min="${constraint.min}"`);
  if (constraint?.max !== undefined) attributes.push(`max="${constraint.max}"`);
  const acceptsFraction = setting.value_type === 'float' || byteSettingKeys.has(setting.key);
  attributes.push(`step="${acceptsFraction ? 'any' : '1'}"`);
  return attributes.join(' ');
}

function validateOptionalOAuthURLInput(value) {
  const normalizedValue = String(value ?? '').trim();
  if (normalizedValue === '') return '';

  const schemeSeparator = normalizedValue.indexOf('://');
  if (schemeSeparator >= 0) {
    const correction = normalizedValue.slice(schemeSeparator + 3);
    if (/^https?:\/\//.test(correction)) {
      return t('settings.validation.oauthURLDuplicatedScheme', { url: correction });
    }
  }

  let parsed;
  try {
    parsed = new URL(normalizedValue);
  } catch (_) {
    return t('settings.validation.oauthURLInvalid');
  }
  if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
    return t('settings.validation.oauthURLInvalid');
  }
  if (parsed.username || parsed.password) {
    return t('settings.validation.oauthURLCredentials');
  }
  if (parsed.search || parsed.hash) {
    return t('settings.validation.oauthURLQueryOrFragment');
  }
  return '';
}

function validateSettingInput(setting, value) {
  const normalizedValue = String(value ?? '');
  if (selectSettingOptions.has(setting.key)) {
    const valid = selectSettingOptions.get(setting.key).some((option) => option.value === normalizedValue);
    return valid ? '' : t('settings.validation.selectListed');
  }
  if (setting.key === 'channel_test_content' && normalizedValue.trim() === '') {
    return t('settings.validation.testContentRequired');
  }
  if (oauthBaseURLSettingKeys.has(String(setting.key || '').toLowerCase())) {
    return validateOptionalOAuthURLInput(normalizedValue);
  }

  if (setting.key === 'reasoning_auto') return validateReasoningAuto(normalizedValue);
  if (setting.key === 'privacy_redaction') return validatePrivacyRedaction(normalizedValue);

  if (setting.key === modelCustomPricingSettingKey) {
    return validateCustomPricingInput(normalizedValue);
  }

  const numeric = setting.value_type === 'int'
    || setting.value_type === 'float'
    || setting.value_type === 'duration'
    || byteSettingKeys.has(setting.key);
  if (!numeric) return '';

  if (normalizedValue.trim() === '') return t('settings.validation.numberRequired');
  const number = Number(normalizedValue);
  if (!Number.isFinite(number)) return t('settings.validation.finiteNumber');
  if (!byteSettingKeys.has(setting.key) && setting.value_type !== 'float' && !Number.isSafeInteger(number)) {
    return t('settings.validation.wholeNumber');
  }

  const constraint = numericConstraintFor(setting);
  if (constraint?.min !== undefined && number < constraint.min) {
    return t('settings.validation.minimum', { value: constraint.min });
  }
  if (constraint?.max !== undefined && number > constraint.max) {
    return t('settings.validation.maximum', { value: constraint.max });
  }
  if (setting.key === 'log_retention_days' && number !== -1 && (number < 1 || number > 365)) {
    return t('settings.validation.logRetention');
  }

  if (byteSettingKeys.has(setting.key)) {
    const bytes = Math.round(number * bytesPerMiB);
    if (!Number.isSafeInteger(bytes)) return t('settings.validation.smallerSize');
    if (number !== 0 && bytes === 0) return t('settings.validation.zeroOrOneByte');
    if (setting.key !== 'responses_ws_max_transcript_bytes' && bytes < 1) {
      return t('settings.validation.oneByteMinimum');
    }
  }
  return '';
}

function validateCustomPricingInput(value) {
  if (new TextEncoder().encode(value).length > maxCustomPricingBytes) {
    return t('settings.validation.customPricingTooLarge');
  }
  let parsed;
  try {
    parsed = JSON.parse(value);
  } catch (_) {
    return t('settings.validation.customPricingJSON');
  }
  if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) {
    return t('settings.validation.customPricingObject');
  }
  const ids = new Set();
  const validID = /^[a-z0-9][a-z0-9._:/-]*$/;
  const allowedFields = new Set([...customPricingContractFields]);
  const finiteNonNegative = (n) => typeof n === 'number' && Number.isFinite(n) && n >= 0;
  const checkObjectFields = (object, fields) => Object.keys(object).every((key) => fields.has(key));
  const checkPrices = (object) => Object.values(object).every(finiteNonNegative);
  for (const [rawID, object] of Object.entries(parsed)) {
    const id = rawID.trim().toLowerCase();
    if (!validID.test(id) || /\s/.test(id) || ids.has(id)) return t('settings.validation.customPricingModelID');
    ids.add(id);
    if (ids.size > maxCustomPricingModels || !object || typeof object !== 'object' || Array.isArray(object)) {
      return ids.size > maxCustomPricingModels
        ? t('settings.validation.customPricingModelLimit', { max: maxCustomPricingModels })
        : t('settings.validation.customPricingObject');
    }
    if (!checkObjectFields(object, allowedFields) || !checkPrices(object)) return t('settings.validation.customPricingFields');
  }
  return '';
}

const reasoningAutoDefaults = { enabled: false, decision_model: '', business_models: [], timeout_ms: 2000 };
/**
 * @brief 保存设置与加载模板接口共用的内置模板标识。
 */
const reasoningBuiltinTemplateIDs = ['jev', 'vllm-sr', 'subq', 'aliyun', 'gemini', 'openai'];
/**
 * @brief 已加载的启用决策渠道逻辑模型，作为判断模型候选。
 */
let reasoningAutoDecisionModels = [];
/**
 * @brief 已加载的判断指令模板；null 表示尚不可安全编辑。
 */
let reasoningAutoTemplates = null;
/**
 * @brief 服务端按最终上游路由计算的模型模板集合；null 表示尚未加载。
 */
let reasoningAutoModelTemplates = null;
// 持久化值无效时编辑器锁定：控件只能显示默认值，任何编辑都会覆盖真实配置，只允许通过重置恢复。
let reasoningAutoLocked = false;

// 与后端 model.RoutingModelName 一致：只有尾部括号内是已知等级、特殊值或非负整数预算才算思考后缀，
// 其余带括号的模型名（如上游真的叫 foo(bar)）是合法的精确名。
function hasThinkingSuffix(name) {
  const match = /^(.*)\(([^(]*)\)$/.exec(name);
  if (!match || !match[1].trim()) return false;
  return /^(none|auto|-1|minimal|low|medium|high|xhigh|max|\+?\d+)$/i.test(match[2].trim());
}

function parseReasoningAuto(value) {
  return validateReasoningAuto(value) ? { ...reasoningAutoDefaults } : { ...reasoningAutoDefaults, ...JSON.parse(value) };
}

/**
 * @brief 序列化编辑器字段，未设置指令模板的旧配置不新增字段。
 * @param config 动态思考配置草稿。
 * @return 可保存的 JSON。
 */
function formatReasoningAuto(config) {
  const { enabled, decision_model, business_models, timeout_ms } = config;
  return JSON.stringify({ enabled, decision_model, business_models, timeout_ms,
    ...(Object.hasOwn(config, 'prompt_template') ? { prompt_template: config.prompt_template } : {}),
    ...(Object.hasOwn(config, 'custom_prompt') ? { custom_prompt: config.custom_prompt } : {}) });
}

/**
 * @brief 检查来自配置或模板接口的完整指令，拒绝未知字段和超过字节限制的文本。
 * @param prompt 指令对象。
 * @return true 表示内容完整且可编辑。
 */
function validReasoningPrompt(prompt) {
  const objectWithFields = (object, fields) => object && typeof object === 'object' && !Array.isArray(object)
    && Object.keys(object).every(key => fields.includes(key));
  const validText = value => typeof value === 'string' && value.trim() && new TextEncoder().encode(value).length <= 8192;
  const validCriteria = (criteria, levels) => objectWithFields(criteria, levels) && levels.every(level => validText(criteria[level]));
  return Boolean(objectWithFields(prompt, ['instructions', 'criteria', 'depth']) && validText(prompt.instructions)
    && validCriteria(prompt.criteria, ['low', 'medium', 'high', 'xhigh', 'max'])
    && (prompt.depth == null || (objectWithFields(prompt.depth, ['instructions', 'criteria'])
      && validText(prompt.depth.instructions) && validCriteria(prompt.depth.criteria, ['high', 'xhigh', 'max']))));
}

/**
 * @brief 校验保存边界，包含关闭状态下的指令格式与 UTF-8 大小限制。
 * @param value 待保存 JSON。
 * @return 无效时返回本地化提示，有效时返回空字符串。
 */
function validateReasoningAuto(value) {
  let config;
  try { config = JSON.parse(value); } catch (_) { return t('settings.reasoningAuto.invalid'); }
  if (!config || typeof config !== 'object' || Array.isArray(config)) return t('settings.reasoningAuto.invalid');
  if ((Object.hasOwn(config, 'prompt_template') && !['', 'auto', 'custom', ...reasoningBuiltinTemplateIDs].includes(config.prompt_template))
    || (config.prompt_template === 'custom'
      ? !validReasoningPrompt(config.custom_prompt) || new TextEncoder().encode(JSON.stringify(config.custom_prompt)).length > 65536
      : Object.hasOwn(config, 'custom_prompt'))) {
    return t('settings.reasoningAuto.promptInvalid');
  }
  config = { ...reasoningAutoDefaults, ...config };
  if (typeof config.enabled !== 'boolean'
    || typeof config.decision_model !== 'string'
    || !Array.isArray(config.business_models)
    || config.business_models.some(model => typeof model !== 'string' || !model.trim() || /[*?]/.test(model) || hasThinkingSuffix(model.trim()))
    || new Set(config.business_models.map(model => model.trim())).size !== config.business_models.length
    || !Number.isSafeInteger(config.timeout_ms) || config.timeout_ms < 100 || config.timeout_ms > 10000
    || (config.enabled && (!config.decision_model.trim() || !config.business_models.length))) {
    return t('settings.reasoningAuto.invalid');
  }
  return '';
}

let reasoningAutoDraft = null;
let reasoningAutoModels = [];
let reasoningAutoPreviousFocus = null;
let reasoningShowSelectedOnly = false;

/**
 * @brief 渲染模态框草稿；无效配置保持锁定直到用户明确重置。
 * @param value 当前设置 JSON。
 */
function renderReasoningAutoEditor(value) {
  reasoningAutoDraft = parseReasoningAuto(value);
  reasoningAutoLocked = Boolean(validateReasoningAuto(value));
  reasoningShowSelectedOnly = false;
  const config = reasoningAutoDraft;
  const disabled = reasoningAutoLocked ? ' disabled' : '';
  const label = key => `<span data-i18n="settings.reasoningAuto.${key}">${escapeHtml(t('settings.reasoningAuto.' + key))}</span>`;
  document.getElementById('reasoningAutoContent').innerHTML = `<div id="reasoningAutoEditor">
    ${reasoningAutoLocked ? `<p class="custom-rules-error" role="alert">${label('locked')} <code>${escapeHtml(value)}</code></p>` : ''}
    <label class="channel-editor-switch reasoning-auto-switch">
      <input type="checkbox" data-reasoning-field="enabled" ${config.enabled ? 'checked' : ''}${disabled}>
      <span class="channel-editor-switch__track" aria-hidden="true"></span>
      ${label('enabled')}
    </label>
    <div class="reasoning-auto-fields">
      <div><label class="form-label" for="reasoningDecisionModel">${label('model')}</label>
        <select class="form-input" id="reasoningDecisionModel" data-reasoning-field="decision_model"${disabled}></select>
      </div>
      <div><label class="form-label" for="reasoningTimeout">${label('timeout')}</label>
        <input class="form-input" id="reasoningTimeout" type="number" min="0.1" max="10" step="0.1" data-reasoning-field="timeout_ms" value="${config.timeout_ms / 1000}"${disabled}>
      </div>
    </div>
    <section id="reasoningPromptEditor" class="reasoning-prompt-editor"></section>
    <div class="settings-dialog-toolbar">
      <h3 id="reasoningBusinessModelsTitle" class="settings-dialog-section-title">${label('businessModels')}
        <button type="button" id="reasoningModelsCount" class="settings-dialog-count" data-action="toggle-reasoning-selected" aria-pressed="false" data-i18n-title="settings.reasoningAuto.showSelectedOnly" title="${escapeHtml(t('settings.reasoningAuto.showSelectedOnly'))}"></button>
      </h3>
      <input type="search" id="reasoningModelSearch" class="form-input settings-dialog-search" data-i18n-placeholder="settings.reasoningAuto.search" placeholder="${escapeHtml(t('settings.reasoningAuto.search'))}" data-i18n-aria-label="settings.reasoningAuto.search" aria-label="${escapeHtml(t('settings.reasoningAuto.search'))}">
    </div>
    <div class="table-container reasoning-model-table-container">
      <table class="modern-table reasoning-model-table" aria-labelledby="reasoningBusinessModelsTitle">
        <thead><tr><th><input type="checkbox" id="reasoningModelsSelectAll" data-i18n-aria-label="common.selectAll" aria-label="${escapeHtml(t('common.selectAll'))}"></th><th data-i18n="common.model">${escapeHtml(t('common.model'))}</th></tr></thead>
        <tbody id="reasoningBusinessModels"></tbody>
      </table>
      <p id="reasoningModelsEmpty" class="settings-dialog-empty" data-i18n="settings.reasoningAuto.empty" hidden>${escapeHtml(t('settings.reasoningAuto.empty'))}</p>
    </div>
    <p class="settings-dialog-note">${label('note')}</p>
  </div>`;
  refreshReasoningModelOptions(config.decision_model);
  renderReasoningPromptEditor();
  renderReasoningBusinessModels();
}

/**
 * @brief 按服务端登记的前缀查找上游模型的内置模板，未登记模型沿用 Jev。
 * @param model 实际上游模型名。
 * @return 内置模板 ID。
 */
function reasoningTemplateForModel(model) {
  const trimmed = model.trim();
  const name = (hasThinkingSuffix(trimmed) ? trimmed.slice(0, trimmed.lastIndexOf('(')) : trimmed).trim().toLowerCase();
  return reasoningAutoTemplates.find(template => template.model_prefixes.some(prefix => name.startsWith(prefix)))?.id || 'jev';
}

/**
 * @brief 使用服务端的最终路由模板集合；不存在的历史模型仅按名称预览默认模板。
 * @return 已确定的模板 ID；模板映射未加载或存在渠道冲突时返回空字符串。
 */
function reasoningAutomaticTemplate() {
  if (!reasoningAutoModelTemplates || !reasoningAutoTemplates) return '';
  const trimmed = reasoningAutoDraft.decision_model.trim();
  const selected = (hasThinkingSuffix(trimmed) ? trimmed.slice(0, trimmed.lastIndexOf('(')) : trimmed).trim();
  if (!Object.hasOwn(reasoningAutoModelTemplates, selected)) return reasoningTemplateForModel(selected);
  const templates = reasoningAutoModelTemplates[selected];
  return templates.length === 1 ? templates[0] : '';
}

/**
 * @brief 获取当前可展示和编辑的完整指令，自动模板存在渠道冲突时不提供误导性预览。
 * @return 指令对象；内置模板尚未加载或自动模板不确定时返回 null。
 */
function currentReasoningPrompt() {
  const selected = reasoningAutoDraft.prompt_template || 'auto';
  if (selected === 'custom') return reasoningAutoDraft.custom_prompt;
  if (!reasoningAutoTemplates) return null;
  const id = selected === 'auto' ? reasoningAutomaticTemplate() : selected;
  return reasoningAutoTemplates.find(template => template.id === id)?.prompt || null;
}

/**
 * @brief 更新模板选择和提示，不替换文本框以保留编辑焦点与光标。
 */
function refreshReasoningPromptSelection() {
  const select = document.getElementById('reasoningPromptTemplate');
  const selected = reasoningAutoDraft.prompt_template || 'auto';
  const automatic = reasoningAutomaticTemplate();
  const templates = reasoningAutoTemplates || [];
  const automaticName = templates.find(template => template.id === automatic)?.name;
  select.innerHTML = `<option value="auto">${escapeHtml(t('settings.reasoningAuto.promptAuto'))}${automaticName ? ` (${escapeHtml(automaticName)})` : ''}</option>`
    + templates.map(template => `<option value="${escapeHtml(template.id)}">${escapeHtml(template.name)}</option>`).join('')
    + (!templates.length && selected !== 'auto' && selected !== 'custom' ? `<option value="${escapeHtml(selected)}">${escapeHtml(selected)}</option>` : '')
    + (selected === 'custom' ? `<option value="custom">${escapeHtml(t('settings.reasoningAuto.promptCustom'))}</option>` : '');
  select.value = selected;
  select.disabled = reasoningAutoLocked || !reasoningAutoTemplates;
  document.getElementById('reasoningPromptRestore').disabled = reasoningAutoLocked || !reasoningAutoTemplates;
  const status = !reasoningAutoTemplates ? 'promptUnavailable' : selected === 'custom' ? 'promptCustomNote'
    : selected === 'auto' && !automatic ? 'promptAmbiguous' : 'promptNote';
  document.getElementById('reasoningPromptStatus').textContent = t('settings.reasoningAuto.' + status);
}

/**
 * @brief 展示可直接编辑的指令与五档标准，Jev 深度判断保留为可折叠高级选项。
 */
function renderReasoningPromptEditor() {
  const prompt = currentReasoningPrompt();
  const disabled = reasoningAutoLocked || !reasoningAutoTemplates || !prompt ? ' disabled' : '';
  const label = key => escapeHtml(t('settings.reasoningAuto.' + key));
  const textarea = (id, path, title, value, rows = 2) => `<div class="reasoning-prompt-field"><label class="form-label" for="${id}">${title}</label><textarea id="${id}" class="form-input" rows="${rows}" data-reasoning-prompt="${path}"${disabled}>${escapeHtml(value)}</textarea></div>`;
  const criteria = (levels, values, prefix = '') => levels.map(level => textarea(`reasoningPrompt${prefix}${level}`, `${prefix ? 'depth.' : ''}criteria.${level}`, level, values[level])).join('');
  document.getElementById('reasoningPromptEditor').innerHTML = `<div class="reasoning-prompt-toolbar">
    <div><label class="form-label" for="reasoningPromptTemplate">${label('promptTemplate')}</label><select id="reasoningPromptTemplate" class="form-input" data-reasoning-field="prompt_template"></select></div>
    <button type="button" id="reasoningPromptRestore" class="btn btn-secondary" data-action="restore-reasoning-prompt">${label('promptRestore')}</button>
    </div><p id="reasoningPromptStatus" class="settings-dialog-note" role="status"></p>
    ${prompt ? `<details class="reasoning-prompt-details"><summary>${label('promptEdit')}</summary>
      ${textarea('reasoningPromptInstructions', 'instructions', label('promptInstructions'), prompt.instructions, 5)}
      <h4 class="settings-dialog-section-title">${label('promptCriteria')}</h4>
      <div class="reasoning-prompt-criteria">${criteria(['low', 'medium', 'high', 'xhigh', 'max'], prompt.criteria)}</div>
      ${prompt.depth ? `<details class="reasoning-prompt-details"><summary>${label('promptDepth')}</summary>
        ${textarea('reasoningPromptDepthInstructions', 'depth.instructions', label('promptInstructions'), prompt.depth.instructions, 4)}
        <div class="reasoning-prompt-criteria">${criteria(['high', 'xhigh', 'max'], prompt.depth.criteria, 'Depth')}</div></details>` : ''}
    </details>` : ''}`;
  refreshReasoningPromptSelection();
}

/**
 * @brief 首次编辑复制完整模板为自定义快照，后续切换模型不覆盖已编辑的任何字段。
 * @param input 用户正在编辑的指令文本框。
 */
function editReasoningPrompt(input) {
  if (input.disabled || reasoningAutoLocked || !reasoningAutoTemplates) return;
  if (reasoningAutoDraft.prompt_template !== 'custom') {
    reasoningAutoDraft.custom_prompt = structuredClone(currentReasoningPrompt());
    reasoningAutoDraft.prompt_template = 'custom';
  }
  const parts = input.dataset.reasoningPrompt.split('.');
  let object = reasoningAutoDraft.custom_prompt;
  for (const part of parts.slice(0, -1)) object = object[part];
  object[parts.at(-1)] = input.value;
  refreshReasoningPromptSelection();
}

// 界面以秒输入，持久化契约仍为整数毫秒；取整消除 0.3 * 1000 这类浮点误差。
function reasoningTimeoutMs(seconds) {
  return Math.round(Number(seconds) * 1000);
}

function renderReasoningBusinessModels() {
  const container = document.getElementById('reasoningBusinessModels');
  if (!container || !reasoningAutoDraft) return;
  const selected = new Set(reasoningAutoDraft.business_models);
  const filter = (document.getElementById('reasoningModelSearch')?.value || '').trim().toLowerCase();
  const models = [...new Set([...reasoningAutoModels, ...selected])].sort((a, b) => a.localeCompare(b))
    .filter(model => (!reasoningShowSelectedOnly || selected.has(model)) && model.toLowerCase().includes(filter));
  container.innerHTML = models.map(model => `<tr><td><input type="checkbox" data-reasoning-model value="${escapeHtml(model)}" aria-label="${escapeHtml(model)}" ${selected.has(model) ? 'checked' : ''}${reasoningAutoLocked ? ' disabled' : ''}></td><td>${escapeHtml(model)}</td></tr>`).join('');
  document.getElementById('reasoningModelsEmpty').hidden = models.length > 0;
  document.getElementById('reasoningModelsCount')?.setAttribute('aria-pressed', String(reasoningShowSelectedOnly));
  updateReasoningModelsSelectAll();
}

function updateReasoningModelsSelectAll() {
  const checkbox = document.getElementById('reasoningModelsSelectAll');
  const rows = Array.from(document.getElementById('reasoningBusinessModels').querySelectorAll('[data-reasoning-model]'));
  const count = rows.filter(row => row.checked).length;
  checkbox.checked = rows.length > 0 && count === rows.length;
  checkbox.indeterminate = count > 0 && count < rows.length;
  checkbox.disabled = reasoningAutoLocked || rows.length === 0;
  const counter = document.getElementById('reasoningModelsCount');
  if (counter) counter.textContent = t('settings.reasoningAuto.selectedCount', { count: reasoningAutoDraft.business_models.length });
}

function refreshReasoningModelOptions(selected) {
  const select = document.getElementById('reasoningDecisionModel');
  if (!select) return;
  const models = [...reasoningAutoDecisionModels];
  if (selected && !models.includes(selected)) models.unshift(selected);
  select.innerHTML = `<option value="">—</option>` + models.map(model => `<option value="${escapeHtml(model)}">${escapeHtml(model)}</option>`).join('');
  select.value = selected || '';
}

function showReasoningAutoError(message) {
  const error = document.getElementById('reasoningAutoError');
  error.textContent = message || '';
  error.hidden = !message;
}

/**
 * @brief 一次加载判断模型、可选业务模型与指令模板；模板失败时保留自定义数据，并允许调整其他设置。
 * @return 加载结果处理完毕后完成的 Promise；已关闭或被重置的草稿不接收结果。
 * @note 候选模型由服务端按启用渠道与等级目录给出，未收录等级的模型不可新选，已选历史仍可取消。
 */
async function loadReasoningAutoOptions() {
  const draft = reasoningAutoDraft;
  let prompts = null;
  let failure = null;
  try {
    prompts = await fetchDataWithAuth('/admin/reasoning-auto/prompts');
  } catch (error) {
    failure = error;
  }
  if (reasoningAutoDraft !== draft) return;
  const errors = [];
  reasoningAutoTemplates = null;
  reasoningAutoModelTemplates = null;
  if (!failure) {
    const decisionModels = prompts?.decision_models;
    const candidates = prompts?.business_models;
    if (Array.isArray(decisionModels) && Array.isArray(candidates)) {
      reasoningAutoDecisionModels = decisionModels.filter(model => typeof model === 'string' && model);
      reasoningAutoModels = [...new Set([...reasoningAutoModels, ...candidates])].filter(model => typeof model === 'string' && model.trim() && !/[*?]/.test(model) && !hasThinkingSuffix(model));
    } else errors.push(t('settings.reasoningAuto.loadFailed'));
    const templates = prompts?.templates;
    const modelTemplates = prompts?.model_templates;
    if (Array.isArray(templates) && templates.length === reasoningBuiltinTemplateIDs.length
      && new Set(templates.map(template => template?.id)).size === reasoningBuiltinTemplateIDs.length
      && templates.every(template => reasoningBuiltinTemplateIDs.includes(template?.id)
        && typeof template.name === 'string' && template.name.trim()
        && Array.isArray(template.model_prefixes) && template.model_prefixes.every(prefix => typeof prefix === 'string' && prefix.length)
        && validReasoningPrompt(template.prompt))
      && modelTemplates && typeof modelTemplates === 'object' && !Array.isArray(modelTemplates)
      && Object.values(modelTemplates).every(ids => Array.isArray(ids) && ids.length > 0
        && ids.every(id => templates.some(template => template.id === id)))) {
      reasoningAutoTemplates = templates;
      reasoningAutoModelTemplates = modelTemplates;
    } else errors.push(t('settings.reasoningAuto.promptLoadFailed'));
  } else errors.push(t('settings.reasoningAuto.loadFailed') + ': ' + failure.message, t('settings.reasoningAuto.promptLoadFailed'));
  refreshReasoningModelOptions(reasoningAutoDraft.decision_model);
  renderReasoningPromptEditor();
  renderReasoningBusinessModels();
  if (errors.length) showReasoningAutoError(errors.join('\n'));
}

/**
 * @brief 打开独立草稿并重新加载模板，关闭或取消不改写设置。
 * @param trigger 用于关闭后恢复焦点的触发元素。
 */
function openReasoningAutoModal(trigger) {
  const modal = document.getElementById('reasoningAutoModal');
  const input = document.getElementById('reasoning_auto');
  if (!modal || !input || !settingDefinitions.has('reasoning_auto')) return;
  reasoningAutoPreviousFocus = trigger || document.activeElement;
  reasoningAutoTemplates = null;
  reasoningAutoModelTemplates = null;
  reasoningAutoDecisionModels = [];
  reasoningAutoModels = [...parseReasoningAuto(input.value).business_models];
  renderReasoningAutoEditor(input.value);
  showReasoningAutoError(null);
  document.querySelector('.app-container')?.setAttribute('inert', '');
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  modal.querySelector('.close-btn')?.focus();
  loadReasoningAutoOptions();
}

function closeReasoningAutoModal() {
  const modal = document.getElementById('reasoningAutoModal');
  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.querySelector('.app-container')?.removeAttribute('inert');
  if (reasoningAutoPreviousFocus?.isConnected) reasoningAutoPreviousFocus.focus();
  reasoningAutoPreviousFocus = null;
  reasoningAutoDraft = null;
}

function applyReasoningAuto() {
  if (!reasoningAutoDraft || reasoningAutoLocked) return;
  const value = formatReasoningAuto(reasoningAutoDraft);
  const error = validateReasoningAuto(value);
  if (error) {
    showReasoningAutoError(error);
    return;
  }
  document.getElementById('reasoning_auto').value = value;
  updateEnabledSummary('reasoning_auto', value);
  setSettingInvalid('reasoning_auto', false);
  updateDirtyStatus();
  closeReasoningAutoModal();
}

/**
 * @brief 绑定动态思考编辑交互，指令编辑从当前内置模板产生自定义快照。
 */
function bindReasoningAutoModal() {
  const modal = document.getElementById('reasoningAutoModal');
  if (!modal || modal.dataset.bound) return;
  modal.dataset.bound = '1';
  modal.addEventListener('click', event => {
    const action = event.target.closest('[data-action]')?.dataset.action;
    if (event.target === modal || action === 'close-reasoning-auto') closeReasoningAutoModal();
    else if (action === 'apply-reasoning-auto') applyReasoningAuto();
    else if (action === 'restore-reasoning-prompt' && reasoningAutoDraft && !reasoningAutoLocked && reasoningAutoTemplates) {
      delete reasoningAutoDraft.prompt_template;
      delete reasoningAutoDraft.custom_prompt;
      renderReasoningPromptEditor();
    }
    else if (action === 'toggle-reasoning-selected') {
      // 只看已选：取消勾选的行保留到下次重绘，误点可直接勾回
      reasoningShowSelectedOnly = !reasoningShowSelectedOnly;
      renderReasoningBusinessModels();
    }
    else if (action === 'reset-reasoning-auto') {
      renderReasoningAutoEditor(settingDefinitions.get('reasoning_auto')?.default_value || formatReasoningAuto(reasoningAutoDefaults));
      showReasoningAutoError(null);
      loadReasoningAutoOptions();
    }
  });
  modal.addEventListener('input', event => {
    if (event.target.id === 'reasoningModelSearch') renderReasoningBusinessModels();
    else if (reasoningAutoDraft && event.target.dataset.reasoningPrompt) editReasoningPrompt(event.target);
    else if (!reasoningAutoLocked && reasoningAutoDraft && event.target.id === 'reasoningTimeout') {
      reasoningAutoDraft.timeout_ms = reasoningTimeoutMs(event.target.value);
    }
  });
  modal.addEventListener('change', event => {
    if (!reasoningAutoDraft || reasoningAutoLocked) return;
    const input = event.target;
    const field = input.dataset.reasoningField;
    if (input.id === 'reasoningModelsSelectAll') {
      const models = new Set(reasoningAutoDraft.business_models);
      document.getElementById('reasoningBusinessModels').querySelectorAll('[data-reasoning-model]').forEach(row => {
        row.checked = input.checked;
        if (input.checked) models.add(row.value);
        else models.delete(row.value);
      });
      reasoningAutoDraft.business_models = [...models];
      updateReasoningModelsSelectAll();
    } else if (input.hasAttribute('data-reasoning-model')) {
      const models = new Set(reasoningAutoDraft.business_models);
      if (input.checked) models.add(input.value);
      else models.delete(input.value);
      reasoningAutoDraft.business_models = [...models];
      updateReasoningModelsSelectAll();
    } else if (field === 'enabled') reasoningAutoDraft.enabled = input.checked;
    else if (field === 'decision_model') {
      reasoningAutoDraft.decision_model = input.value;
      renderReasoningPromptEditor();
    } else if (field === 'prompt_template' && reasoningAutoTemplates && !input.disabled) {
      if (input.value === 'auto') delete reasoningAutoDraft.prompt_template;
      else reasoningAutoDraft.prompt_template = input.value;
      if (input.value !== 'custom') delete reasoningAutoDraft.custom_prompt;
      renderReasoningPromptEditor();
    }
    else if (field === 'timeout_ms') reasoningAutoDraft.timeout_ms = reasoningTimeoutMs(input.value);
  });
  modal.addEventListener('keydown', event => {
    if (event.key === 'Tab') trapModalFocus(modal, event);
  });
}

/**
 * @brief 与后端空 JSON 配置相同的隐私设置。
 */
const privacyRedactionDefaults = {
  enabled: false, secrets: true, personal: false,
  kinds: { ssn: true, passport: true, iban: true, birthday: true, mac: true, serial: true, home: false, userhost: false, ip: false, bucket: false },
  words: [], words_any_case: false, words_whole: false, rules: [], allow: [], block_kinds: []
};
/**
 * @brief 编辑器分组，个人信息和设备类型中与 kinds 同名的项可以单独关闭检测。
 */
const privacyBuiltinGroups = {
  Secret: ['API_KEY', 'PRIVATE_KEY', 'PASSWORD', 'SECRET', 'TOKEN'],
  Personal: ['EMAIL', 'PHONE', 'ID_CARD', 'BANK_CARD', 'SSN', 'PASSPORT', 'IBAN', 'BIRTHDAY'],
  Device: ['MAC', 'SERIAL', 'IP', 'BUCKET'],
  Identity: ['USERNAME', 'HOSTNAME'],
  Word: ['WORD']
};
/**
 * @brief 页签顺序同时用于方向键导航。
 */
const privacyTabs = ['Basic', 'Custom', 'Test'];
/**
 * @brief 后端允许的自定义类型名称格式。
 */
const privacyRuleKindPattern = /^[A-Z][A-Z0-9_]{0,23}$/;
let privacyRedactionDraft = null;
let privacyRedactionLocked = false;
let privacyRedactionPreviousFocus = null;
/**
 * @brief 当前导入预览及其已校验规则，源数据变化后清除。
 */
let privacyRuleImport = null;
let privacyTestSample = ''; // 只在编辑弹窗打开期间保留，不进入草稿或设置
let privacyTestSeq = 0;

// 与服务端 privacy.ParseConfig 一致：类型去掉首尾空白，留空即 CUSTOM。调用方先确认是字符串或未填。
const privacyRuleKind = kind => (kind ?? '').trim() || 'CUSTOM';

/**
 * @brief 检查规则字段和长度，RE2 语法由后端校验。
 * @param rule 待检查的规则。
 * @return 规则对象符合配置结构时为 true。
 */
function validPrivacyRule(rule) {
  const fields = ['kind', 'prefix', 'regex'];
  if (!rule || typeof rule !== 'object' || Array.isArray(rule)
    || Object.keys(rule).some(key => !fields.includes(key))
    || fields.some(key => rule[key] !== undefined && typeof rule[key] !== 'string')
    || !privacyRuleKindPattern.test(privacyRuleKind(rule.kind))) return false;
  const prefix = rule.prefix || '';
  const regex = rule.regex || '';
  return Boolean(prefix) !== Boolean(regex)
    && (prefix ? [...prefix].length >= 3 && [...prefix].length <= 64 : [...regex].length <= 300);
}

/**
 * @brief 将规则转换为可持久化和导出的标准结构。
 * @param rule UI 草稿或已通过结构校验的规则。
 * @return 标准化类型并省略不用的匹配字段后的规则。
 */
function formatPrivacyRule(rule) {
  const result = { kind: privacyRuleKind(rule.kind) };
  if (rule.prefix) result.prefix = rule.prefix;
  if (rule.regex) result.regex = rule.regex;
  return result;
}

/**
 * @brief 按检测来源组织处理选项，保留可以单独切换到“不处理”的内置类型。
 * @param config 补全默认值的草稿。
 * @return 各组可编辑的类型，同名自定义规则共用一个处理选项。
 */
function privacyModeGroups(config) {
  const { Secret, Personal, Device, Identity, Word } = privacyBuiltinGroups;
  const { home, userhost } = config.kinds;
  const custom = config.rules.map(rule => privacyRuleKind(rule.kind)).filter(kind => privacyRuleKindPattern.test(kind));
  return {
    Secret: config.secrets ? Secret : [],
    Personal: config.personal ? Personal : [],
    Device: config.personal ? Device : [],
    Identity: config.personal ? Identity.filter(kind => kind === 'USERNAME' ? home || userhost : userhost) : [],
    Word: config.words.length ? Word : [],
    Custom: [...new Set(custom)]
  };
}

/**
 * @brief 汇总实际启用检测的类型，自定义规则可独立产生同名类型。
 * @param config 已补全默认值的草稿。
 * @return 可设置为拦截的类型。
 */
function privacyBlockKinds(config) {
  const { Custom, ...builtin } = privacyModeGroups(config);
  const kinds = Object.values(builtin).flat().filter(kind => config.kinds[kind.toLowerCase()] !== false);
  return new Set([...kinds, ...Custom]);
}

/**
 * @brief 格式化可在编辑器和预览中识别的拦截类型。
 * @param kind 拦截类型标识。
 * @return 内置类型的翻译及标识，或自定义类型名称。
 */
function privacyBlockKindName(kind) {
  if (!Object.values(privacyBuiltinGroups).some(group => group.includes(kind))) return kind;
  const label = t('settings.privacyRedaction.blockKind.' + kind);
  return label === kind ? kind : `${label} (${kind})`;
}

/**
 * @brief 校验隐私配置的前端结构及选定拦截项。
 * @param value 待保存的 JSON 设置。
 * @return 已翻译的校验提示，空字符串表示通过。
 */
function validatePrivacyRedaction(value) {
  const invalid = key => t('settings.privacyRedaction.' + key);
  const object = item => item && typeof item === 'object' && !Array.isArray(item);
  if (new TextEncoder().encode(value).length > 2 * 1024 * 1024) return invalid('invalid');
  let config;
  try { config = JSON.parse(value); } catch (_) { return invalid('invalid'); }
  if (!object(config) || Object.keys(config).some(key => !Object.hasOwn(privacyRedactionDefaults, key))) return invalid('invalid');
  config = { ...privacyRedactionDefaults, ...config };
  if (['enabled', 'secrets', 'personal', 'words_any_case', 'words_whole'].some(key => typeof config[key] !== 'boolean')
    || !object(config.kinds)
    || Object.entries(config.kinds).some(([key, value]) => !Object.hasOwn(privacyRedactionDefaults.kinds, key) || typeof value !== 'boolean')) return invalid('invalid');
  for (const field of ['words', 'allow']) {
    if (!Array.isArray(config[field]) || config[field].length > 256
      || config[field].some(item => typeof item !== 'string' || !item.trim() || [...item].length > 512 || /[\r\n]/.test(item))) return invalid('invalidList');
  }
  if (!Array.isArray(config.rules) || config.rules.length > 32 || !config.rules.every(validPrivacyRule)) return invalid('invalidRules');
  const blockKinds = privacyBlockKinds({ ...config, kinds: { ...privacyRedactionDefaults.kinds, ...config.kinds } });
  if (!Array.isArray(config.block_kinds) || new Set(config.block_kinds).size !== config.block_kinds.length
    || !config.block_kinds.every(kind => blockKinds.has(kind))) return invalid('invalidBlockKinds');
  return '';
}

/**
 * @brief 以独立的草稿读取隐私配置并填入遗漏的默认值。
 * @param value 已存的隐私配置 JSON。
 * @return 可编辑草稿，无效配置以默认值初始化并由调用者锁定。
 */
function parsePrivacyRedaction(value) {
  const config = validatePrivacyRedaction(value) ? {} : JSON.parse(value);
  return {
    ...privacyRedactionDefaults, ...config,
    kinds: { ...privacyRedactionDefaults.kinds, ...config.kinds },
    words: [...(config.words || [])], allow: [...(config.allow || [])],
    rules: (config.rules || []).map(formatPrivacyRule),
    block_kinds: [...(config.block_kinds || [])].sort()
  };
}

/**
 * @brief 按稳定顺序编码草稿，忽略拦截类型的选择顺序。
 * @param config 隐私配置草稿。
 * @return 可用于比较与提交的 JSON 字符串。
 */
function formatPrivacyRedaction(config) {
  return JSON.stringify({ ...config, rules: config.rules.map(formatPrivacyRule), block_kinds: [...config.block_kinds].sort() });
}

function privacyRedactionLabel(key) {
  return `<span data-i18n="settings.privacyRedaction.${key}">${escapeHtml(t('settings.privacyRedaction.' + key))}</span>`;
}

/**
 * @brief 从待保存的配置生成隐私编辑弹窗并清除旧导入预览。
 * @param value 系统设置表单中的隐私配置 JSON。
 */
function renderPrivacyRedactionEditor(value) {
  privacyRuleImport = null;
  privacyRedactionLocked = Boolean(validatePrivacyRedaction(value));
  privacyRedactionDraft = parsePrivacyRedaction(value);
  const config = privacyRedactionDraft;
  const disabled = privacyRedactionLocked ? ' disabled' : '';
  const label = privacyRedactionLabel;
  const checkbox = (field, checked, key = field) => `<label class="privacy-redaction-checkbox"><input type="checkbox" data-privacy-field="${field}"${checked ? ' checked' : ''}${disabled}>${label(key)}</label>`;
  const toggle = (field, key) => `<label class="channel-editor-switch privacy-card-switch"><input type="checkbox" data-privacy-field="${field}"${config[field] ? ' checked' : ''}${disabled}
    aria-label="${escapeHtml(t('settings.privacyRedaction.' + key))}" data-i18n-aria-label="settings.privacyRedaction.${key}"><span class="channel-editor-switch__track" aria-hidden="true"></span></label>`;
  const head = (name, key, extra = '') => `<div class="privacy-card-head"><div class="privacy-card-title"><h3 id="privacy${name}Title">${label(key)}</h3>
    <span class="privacy-count" id="privacy${name}Count"></span></div>${extra}</div>`;
  document.getElementById('privacyRedactionContent').innerHTML = `<div id="privacyRedactionEditor">
    ${privacyRedactionLocked ? `<p class="custom-rules-error" role="alert">${label('locked')} <code>${escapeHtml(value)}</code></p>` : ''}
    <section id="privacyPanelBasic" role="tabpanel" aria-labelledby="privacyTabBasic">
      <div class="privacy-global">
        <label class="channel-editor-switch privacy-redaction-enable">
          <input type="checkbox" data-privacy-field="enabled"${config.enabled ? ' checked' : ''}${disabled}>
          <span class="channel-editor-switch__track" aria-hidden="true"></span>${label('enabled')}
        </label>
        <p class="privacy-redaction-help">${label('globalHelp')}</p>
      </div>
      <section class="privacy-card" aria-labelledby="privacySecretsTitle">
        ${head('Secrets', 'secrets', toggle('secrets', 'detectSecrets'))}
        <div class="privacy-card-body" id="privacySecretsOptions">
          <div class="privacy-modes" id="privacySecretModes"></div>
        </div>
      </section>
      <section class="privacy-card" aria-labelledby="privacyPersonalTitle">
        ${head('Personal', 'personal', toggle('personal', 'detectPersonal'))}
        <div class="privacy-card-body" id="privacyPersonalOptions">
          <div class="privacy-modes" id="privacyPersonalModes"></div>
          <h4 class="privacy-subtitle">${label('device')}</h4>
          <div class="privacy-modes" id="privacyDeviceModes"></div>
          <div class="privacy-redaction-inline">
            ${checkbox('kinds.home', config.kinds.home, 'kind.home')}
            ${checkbox('kinds.userhost', config.kinds.userhost, 'kind.userhost')}
          </div>
          <div class="privacy-modes" id="privacyIdentityModes"></div>
        </div>
      </section>
    </section>
    <section id="privacyPanelCustom" role="tabpanel" aria-labelledby="privacyTabCustom" hidden>
      <p class="privacy-panel-note">${label('customHelp')}</p>
      <section class="privacy-card" aria-labelledby="privacyWordsTitle">
        ${head('Words', 'wordsTitle')}
        <div class="privacy-card-body">
          <p class="privacy-redaction-help" id="privacyWordsHelp">${label('wordsHelp')}</p>
          <textarea id="privacyWords" class="form-input" rows="3" data-privacy-field="words" aria-labelledby="privacyWordsTitle" aria-describedby="privacyWordsHelp"
            placeholder="${escapeHtml(t('settings.privacyRedaction.words'))}" data-i18n-placeholder="settings.privacyRedaction.words" spellcheck="false"${disabled}>${escapeHtml(config.words.join('\n'))}</textarea>
          <div class="privacy-redaction-inline">${checkbox('words_any_case', config.words_any_case)}${checkbox('words_whole', config.words_whole)}</div>
          <div class="privacy-modes" id="privacyWordModes"></div>
        </div>
      </section>
      <section class="privacy-card" aria-labelledby="privacyRulesTitle">
        ${head('Rules', 'patterns', `<div class="privacy-redaction-actions">
          <button type="button" id="privacyCopyRules" class="btn btn-secondary" data-action="copy-privacy-rules"${disabled}>${label('copyRules')}</button>
          <button type="button" id="privacyAddRule" class="btn btn-primary" data-action="add-privacy-rule"${disabled}>${label('addRule')}</button>
        </div>`)}
        <div class="privacy-card-body">
          <details class="privacy-disclosure">
            <summary>${label('ruleGuide')}</summary>
            <p class="privacy-redaction-help" id="privacyRulesHelp">${label('rulesHelp')}</p>
            <p class="privacy-redaction-help">${label('ruleMatchingHelp')}</p>
          </details>
          <div class="table-container mobile-card-table-container privacy-redaction-rules-container"><table class="modern-table mobile-card-table privacy-redaction-rules" aria-labelledby="privacyRulesTitle" aria-describedby="privacyRulesHelp">
            <thead><tr><th>${label('ruleKind')}</th><th>${label('rulePrefix')}</th><th>${label('ruleRegex')}</th><th>${label('ruleActions')}</th></tr></thead>
            <tbody id="privacyRuleRows"></tbody>
          </table></div>
          <p class="privacy-rules-empty">${label('rulesEmpty')}</p>
          <div class="privacy-modes" id="privacyCustomModes"></div>
          <details class="privacy-disclosure">
            <summary>${label('importRules')}</summary>
            <div class="privacy-redaction-import-body">
              <p class="privacy-redaction-help" id="privacyImportHelp">${label('importHelp')}</p>
              <textarea id="privacyImportInput" class="form-input" rows="4" aria-describedby="privacyImportHelp" data-i18n-aria-label="settings.privacyRedaction.importRules" aria-label="${escapeHtml(t('settings.privacyRedaction.importRules'))}" spellcheck="false"${disabled}></textarea>
              <div class="privacy-redaction-actions">
                <button type="button" id="privacyPreviewImport" class="btn btn-secondary" data-action="preview-privacy-import" disabled>${label('previewImport')}</button>
                <button type="button" id="privacyAppendImport" class="btn btn-primary" data-action="append-privacy-import" disabled>${label('appendImport')}</button>
              </div>
              <div id="privacyImportStatus" class="privacy-redaction-help privacy-redaction-import-status" role="status"></div>
              <pre id="privacyImportPreview" class="privacy-redaction-test-output" hidden></pre>
            </div>
          </details>
        </div>
      </section>
      <section class="privacy-card" aria-labelledby="privacyAllowTitle">
        ${head('Allow', 'allow')}
        <div class="privacy-card-body">
          <p class="privacy-redaction-help" id="privacyAllowHelp">${label('allowHelp')}</p>
          <textarea id="privacyAllow" class="form-input" rows="3" data-privacy-field="allow" aria-labelledby="privacyAllowTitle" aria-describedby="privacyAllowHelp" spellcheck="false"${disabled}>${escapeHtml(config.allow.join('\n'))}</textarea>
        </div>
      </section>
    </section>
  </div>`;
  renderPrivacyRedactionRules();
  document.getElementById('privacyTabTest').disabled = privacyRedactionLocked;
  selectPrivacyTab('Basic');
}

/**
 * @brief 切换编辑页签，离开预览即移除 DOM 中的样例、结果并使在途响应失效。
 * @param name 选中的页签名。
 */
function selectPrivacyTab(name) {
  if (name === 'Test' && privacyRedactionLocked) return;
  for (const tab of privacyTabs) {
    const button = document.getElementById('privacyTab' + tab);
    button.setAttribute('aria-selected', String(tab === name));
    button.tabIndex = tab === name ? 0 : -1;
    document.getElementById('privacyPanel' + tab).hidden = tab !== name;
  }
  document.getElementById('privacyRedactionModal').querySelector('.settings-dialog-body').scrollTop = 0;
  clearPrivacyRedactionTest();
  document.getElementById('privacyTestInput').value = name === 'Test' ? privacyTestSample : '';
  syncPrivacyRedactionTestButton();
  if (name === 'Test' && privacyTestSample) runPrivacyRedactionTest();
}

function clearPrivacyRedactionTest() {
  privacyTestSeq++;
  setPrivacyRedactionTestStatus('');
  renderPrivacyRedactionWarnings('privacyTestWarnings', []);
  const result = document.getElementById('privacyTestResult');
  if (result) {
    result.hidden = true;
    result.replaceChildren();
  }
}

function setPrivacyRedactionTestStatus(message, isError = false) {
  const status = document.getElementById('privacyTestStatus');
  if (!status) return;
  status.textContent = message;
  status.classList.toggle('is-error', isError);
}

function syncPrivacyRedactionTestButton(busy = false) {
  const button = document.getElementById('privacyTestRun');
  if (!button) return;
  button.disabled = busy || privacyRedactionLocked || !privacyTestSample;
  if (busy) button.setAttribute('aria-busy', 'true');
  else button.removeAttribute('aria-busy');
}

function renderPrivacyRedactionWarnings(id, warnings = []) {
  const messages = warnings.filter(warning => warning.code === 'broad_pattern')
    .map(warning => t('settings.privacyRedaction.broadPattern', { index: warning.rule_index + 1 }));
  const element = document.getElementById(id);
  element.textContent = messages.length ? [t('settings.privacyRedaction.warningTitle'), ...messages].join('\n') : '';
  element.hidden = !messages.length;
}

/**
 * @brief 展示样例命中、替换文本和实际策略会做出的拦截决定。
 * @param result 隐私预览接口返回的数据。
 */
function renderPrivacyRedactionTestResult({ masked = '', hits = [], warnings = [], blocked = false, blocked_kinds: blockedKinds = [] }) {
  const result = document.getElementById('privacyTestResult');
  renderPrivacyRedactionWarnings('privacyTestWarnings', warnings);
  if (!hits.length) {
    setPrivacyRedactionTestStatus(t('settings.privacyRedaction.testNoHits'));
    return;
  }
  let status = blocked ? 'testBlocked' : 'testHits';
  const params = { count: hits.length };
  if (blocked && blockedKinds.length) {
    status = 'testBlockedKinds';
    params.kinds = blockedKinds.map(privacyBlockKindName).join(t('settings.msg.listSeparator'));
  }
  setPrivacyRedactionTestStatus(t('settings.privacyRedaction.' + status, params), blocked);
  const element = (tag, className, text) => {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text !== undefined) node.textContent = text;
    return node;
  };
  const output = element('pre', 'privacy-redaction-test-output', masked);
  output.tabIndex = 0;
  output.setAttribute('aria-label', t('settings.privacyRedaction.testOutput'));
  window.highlightPrivacyPlaceholders(output);
  const values = new Map(hits.map(hit => [hit.placeholder, hit.value]));
  for (const mark of output.querySelectorAll('mark')) mark.title = values.get(mark.textContent) || '';
  const list = element('ul', 'privacy-redaction-test-hits');
  list.setAttribute('aria-label', t('settings.privacyRedaction.testHitList'));
  for (const hit of hits) {
    const item = element('li');
    const source = hit.source === 'word' ? t('settings.privacyRedaction.hitWord', { index: hit.rule_index + 1 })
      : hit.source === 'custom' ? t('settings.privacyRedaction.hitCustom', { index: hit.rule_index + 1, kind: hit.kind })
        : t('settings.privacyRedaction.hitBuiltin', { kind: hit.kind });
    item.append(element('span', 'privacy-redaction-test-kind', source), element('code', '', hit.value));
    list.append(item);
  }
  result.replaceChildren(output, list);
  result.hidden = false;
}

/**
 * @brief 用当前草稿检查样例并丢弃已经过期的结果。
 */
async function runPrivacyRedactionTest() {
  if (!privacyRedactionDraft || privacyRedactionLocked || !privacyTestSample) return;
  clearPrivacyRedactionTest();
  const config = formatPrivacyRedaction(privacyRedactionDraft);
  const invalid = validatePrivacyRedaction(config);
  if (invalid) {
    setPrivacyRedactionTestStatus(invalid, true);
    return;
  }
  if (new TextEncoder().encode(privacyTestSample).length > 64 * 1024) {
    setPrivacyRedactionTestStatus(t('settings.privacyRedaction.testTooLong'), true);
    return;
  }
  const seq = privacyTestSeq;
  syncPrivacyRedactionTestButton(true);
  try {
    const result = await fetchPrivacyRedactionPreview(config, privacyTestSample);
    if (seq === privacyTestSeq) renderPrivacyRedactionTestResult(result || {});
  } catch (err) {
    if (seq === privacyTestSeq) setPrivacyRedactionTestStatus(t('settings.privacyRedaction.testFailed') + ': ' + err.message, true);
  } finally {
    if (seq === privacyTestSeq) syncPrivacyRedactionTestButton();
  }
}

/**
 * @brief 刷新规则编辑行及依赖规则列表的操作。
 */
function renderPrivacyRedactionRules() {
  showPrivacyRedactionError(null);
  const disabled = privacyRedactionLocked ? ' disabled' : '';
  document.getElementById('privacyRuleRows').innerHTML = privacyRedactionDraft.rules.map((rule, index) => `<tr class="mobile-card-row">
    ${['kind', 'prefix', 'regex'].map(field => {
      const label = escapeHtml(t('settings.privacyRedaction.rule' + field[0].toUpperCase() + field.slice(1)));
      return `<td data-mobile-label="${label}"><input class="form-input" type="text" data-privacy-rule="${field}" data-privacy-index="${index}" value="${escapeHtml(rule[field] || '')}" aria-label="${label}" spellcheck="false"${disabled}></td>`;
    }).join('')}
    <td><button type="button" class="btn-icon privacy-redaction-remove" data-action="remove-privacy-rule" data-privacy-index="${index}" aria-label="${escapeHtml(t('settings.privacyRedaction.removeRule'))}"${disabled}>&times;</button></td>
  </tr>`).join('');
  const addButton = document.getElementById('privacyAddRule');
  if (addButton) addButton.disabled = privacyRedactionLocked || privacyRedactionDraft.rules.length >= 32;
  document.getElementById('privacyCopyRules').disabled = privacyRedactionLocked || !privacyRedactionDraft.rules.length;
  renderPrivacyModes();
}

/**
 * @brief 生成一行互斥的处理方式，自定义类型与同名内置类型共用拦截设置。
 * @param group 检测来源。
 * @param kind 已校验的命中类型。
 * @return 带可访问名称的单选组。
 */
function privacyModeRow(group, kind) {
  const config = privacyRedactionDraft;
  const custom = group === 'Custom';
  const key = kind.toLowerCase();
  const optional = !custom && Object.hasOwn(config.kinds, key);
  const current = optional && !config.kinds[key] ? 'off' : config.block_kinds.includes(kind) ? 'block' : 'mask';
  const name = custom ? privacyBlockKindName(kind) : t('settings.privacyRedaction.blockKind.' + kind);
  const modes = optional ? ['off', 'mask', 'block'] : ['mask', 'block'];
  return `<div class="privacy-mode-row" role="radiogroup" aria-label="${escapeHtml(name)}">
    <span title="${kind}">${escapeHtml(name)}</span>
    <div class="privacy-mode-options">${modes.map(mode => `<label>
      <input type="radio" name="privacy-${group}-${kind}" data-privacy-group="${group}" data-privacy-field="mode.${kind}" value="${mode}"${current === mode ? ' checked' : ''}${privacyRedactionLocked ? ' disabled' : ''}>
      ${privacyRedactionLabel(mode)}</label>`).join('')}</div>
  </div>`;
}

/**
 * @brief 更新列表折叠时仍可见的条目数。
 * @param name 词表、规则或允许名单分组名。
 */
function updatePrivacyCount(name) {
  const count = privacyRedactionDraft[name.toLowerCase()].length;
  document.getElementById('privacy' + name + 'Count').textContent = t('settings.privacyRedaction.count', { count });
}

/**
 * @brief 同步按来源显示的动作、分组摘要和无可用检测的拦截项。
 * @param activeGroup 保留用户正在操作的单选组，避免方向键切换时丢失焦点。
 */
function renderPrivacyModes(activeGroup) {
  const config = privacyRedactionDraft;
  const groups = privacyModeGroups(config);
  for (const [group, kinds] of Object.entries(groups)) {
    if (group === activeGroup) continue;
    document.getElementById('privacy' + group + 'Modes').innerHTML = kinds.map(kind => privacyModeRow(group, kind)).join('');
  }
  for (const name of ['Secrets', 'Personal']) {
    const enabled = config[name.toLowerCase()];
    document.getElementById('privacy' + name + 'Options').hidden = !enabled;
    const kinds = name === 'Secrets' ? groups.Secret : [...groups.Personal, ...groups.Device, ...groups.Identity];
    const active = kinds.filter(kind => config.kinds[kind.toLowerCase()] !== false);
    const block = active.filter(kind => config.block_kinds.includes(kind)).length;
    document.getElementById('privacy' + name + 'Count').textContent = enabled
      ? t('settings.privacyRedaction.summary', { mask: active.length - block, block })
      : t('settings.privacyRedaction.disabled');
  }
  for (const name of ['Words', 'Rules', 'Allow']) updatePrivacyCount(name);
  const available = privacyBlockKinds(config);
  const missing = config.block_kinds.filter(kind => !available.has(kind));
  document.getElementById('privacyConflict').hidden = !missing.length;
  document.getElementById('privacyConflictText').textContent = missing.length
    ? t('settings.privacyRedaction.conflicts', { kinds: missing.map(privacyBlockKindName).join(t('settings.msg.listSeparator')) }) : '';
}

/**
 * @brief 更改单项处理方式。关闭内置检测时保留同名自定义规则需要的拦截。
 * @param input 用户选中的处理方式。
 */
function updatePrivacyMode(input) {
  const config = privacyRedactionDraft;
  const kind = input.dataset.privacyField.slice(5);
  const key = kind.toLowerCase();
  if (input.dataset.privacyGroup !== 'Custom' && Object.hasOwn(config.kinds, key)) {
    config.kinds[key] = input.value !== 'off';
  }
  const selected = new Set(config.block_kinds);
  if (input.value === 'block') selected.add(kind);
  else if (input.value === 'mask' || !privacyBlockKinds(config).has(kind)) selected.delete(kind);
  config.block_kinds = [...selected];
  renderPrivacyModes(input.dataset.privacyGroup);
}

/**
 * @brief 复用服务端配置校验及隔离的样例检查接口。
 * @param config 隐私配置 JSON。
 * @param text 待检查文本，空字符串只校验配置。
 * @return 服务端预览结果，配置无效时拒绝。
 */
function fetchPrivacyRedactionPreview(config, text) {
  return fetchDataWithAuth('/admin/privacy-redaction/preview', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ config, text })
  });
}

/**
 * @brief 更新内嵌导入提示。
 * @param message 已翻译提示，空字符串清除提示。
 * @param isError 是否用错误样式显示。
 */
function setPrivacyImportStatus(message, isError = false) {
  const status = document.getElementById('privacyImportStatus');
  status.textContent = message;
  status.classList.toggle('is-error', isError);
}

/**
 * @brief 丢弃源内容已改变的导入预览并允许重新校验。
 */
function clearPrivacyRuleImport() {
  privacyRuleImport = null;
  const previewButton = document.getElementById('privacyPreviewImport');
  previewButton.disabled = privacyRedactionLocked || !document.getElementById('privacyImportInput').value.trim();
  previewButton.removeAttribute('aria-busy');
  document.getElementById('privacyAppendImport').disabled = true;
  const preview = document.getElementById('privacyImportPreview');
  preview.textContent = '';
  preview.hidden = true;
  setPrivacyImportStatus('');
}

/**
 * @brief 解析规则数组或逐行的前缀和 TSV 规则。
 * @param source 用户粘贴的导入内容。
 * @return 待校验的规则；合法 JSON 但不是数组时返回 null。
 * @details 以 [ 或 { 开头但不是合法 JSON 的内容视为逐行前缀。
 */
function parsePrivacyRuleImport(source) {
  const trimmed = source.trim();
  if (trimmed.startsWith('[') || trimmed.startsWith('{')) {
    try {
      const parsed = JSON.parse(trimmed);
      return Array.isArray(parsed) ? parsed : null;
    } catch (_) {
      // 非合法 JSON 时按逐行前缀处理，如 [ACME]_ 或 {tenant}_
    }
  }
  return source.split(/\r?\n/).filter(line => line.trim()).map(line => {
    if (!line.includes('\t')) return { prefix: line.trim() };
    const [kind, field, ...value] = line.split('\t');
    return value.length && ['prefix', 'regex'].includes(field.trim()) ? { kind, [field.trim()]: value.join('\t') } : null;
  });
}

/**
 * @brief 对追加候选去重并调用服务端校验，只有当前输入可进入确认阶段。
 */
async function previewPrivacyRuleImport() {
  const source = document.getElementById('privacyImportInput').value;
  const button = document.getElementById('privacyPreviewImport');
  if (button.disabled) return;
  clearPrivacyRuleImport();
  const invalid = key => setPrivacyImportStatus(t('settings.privacyRedaction.' + key), true);
  if (new TextEncoder().encode(source).length > 2 * 1024 * 1024) return invalid('importTooLarge');
  const parsed = parsePrivacyRuleImport(source);
  if (!parsed) return invalid('importInvalidFormat');
  const invalidIndex = parsed.findIndex(rule => !validPrivacyRule(rule));
  if (invalidIndex !== -1) {
    setPrivacyImportStatus(t('settings.privacyRedaction.importInvalidRule', { index: invalidIndex + 1 }), true);
    return;
  }
  const currentRules = privacyRedactionDraft.rules;
  const seen = new Set(currentRules.map(rule => JSON.stringify(formatPrivacyRule(rule))));
  const rules = [];
  for (const input of parsed) {
    const rule = formatPrivacyRule(input);
    const key = JSON.stringify(rule);
    if (seen.has(key)) continue;
    seen.add(key);
    rules.push(rule);
  }
  const duplicates = parsed.length - rules.length;
  if (currentRules.length + rules.length > 32) return invalid('importRuleLimit');
  if (!rules.length) {
    setPrivacyImportStatus(t('settings.privacyRedaction.importReady', { count: 0, duplicates }));
    return;
  }
  const request = { rules };
  privacyRuleImport = request;
  button.disabled = true;
  button.setAttribute('aria-busy', 'true');
  try {
    await fetchPrivacyRedactionPreview(JSON.stringify({ rules }), '');
    if (privacyRuleImport !== request) return;
    const preview = document.getElementById('privacyImportPreview');
    preview.textContent = JSON.stringify(rules, null, 2);
    preview.hidden = false;
    document.getElementById('privacyAppendImport').disabled = false;
    setPrivacyImportStatus(t('settings.privacyRedaction.importReady', { count: rules.length, duplicates }));
  } catch (err) {
    if (privacyRuleImport === request) {
      setPrivacyImportStatus(err.message, true);
    }
  } finally {
    if (privacyRuleImport === request) {
      button.disabled = false;
      button.removeAttribute('aria-busy');
    }
  }
}

/**
 * @brief 将格式有效的草稿规则复制为可直接导入的 JSON 数组。
 */
async function copyPrivacyRules() {
  const { rules } = privacyRedactionDraft;
  if (!rules.length) return;
  if (!rules.every(validPrivacyRule)) {
    showPrivacyRedactionError(t('settings.privacyRedaction.invalidRules'));
    return;
  }
  showPrivacyRedactionError(null);
  try {
    await window.copyToClipboard(JSON.stringify(rules.map(formatPrivacyRule), null, 2));
    window.showNotification(t('settings.privacyRedaction.rulesCopied'), 'success');
  } catch (_) {
    window.showNotification(t('settings.privacyRedaction.copyRulesFailed'), 'error');
  }
}

function showPrivacyRedactionError(message) {
  const error = document.getElementById('privacyRedactionError');
  error.textContent = message || '';
  error.hidden = !message;
}

function openPrivacyRedactionModal(trigger) {
  const modal = document.getElementById('privacyRedactionModal');
  const input = document.getElementById('privacy_redaction');
  if (!modal || !input || !settingDefinitions.has('privacy_redaction')) return;
  privacyRedactionPreviousFocus = trigger || document.activeElement;
  renderPrivacyRedactionEditor(input.value);
  document.querySelector('.app-container')?.setAttribute('inert', '');
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  modal.querySelector('.close-btn')?.focus();
}

/**
 * @brief 关闭隐私编辑弹窗并丢弃未应用的草稿和粘贴内容。
 */
function closePrivacyRedactionModal() {
  const modal = document.getElementById('privacyRedactionModal');
  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.querySelector('.app-container')?.removeAttribute('inert');
  if (privacyRedactionPreviousFocus?.isConnected) privacyRedactionPreviousFocus.focus();
  privacyRedactionPreviousFocus = null;
  privacyRedactionDraft = null;
  privacyRuleImport = null;
  document.getElementById('privacyRedactionContent').innerHTML = '';
  privacyTestSample = '';
  document.getElementById('privacyTestInput').value = '';
  clearPrivacyRedactionTest();
}

/**
 * @brief 将草稿通过保存时的服务端规则校验后应用到设置表单。
 * @note 校验失败时保留草稿并显示原因，期间关闭或继续编辑则丢弃过期结果。
 */
async function applyPrivacyRedaction() {
  const draft = privacyRedactionDraft;
  if (!draft || privacyRedactionLocked) return;
  const value = formatPrivacyRedaction(draft);
  const error = validatePrivacyRedaction(value);
  if (error) { showPrivacyRedactionError(error); return; }
  const applyButton = document.getElementById('privacyRedactionModal')?.querySelector('[data-action="apply-privacy-redaction"]');
  if (applyButton?.disabled) return;
  if (applyButton) {
    applyButton.disabled = true;
    applyButton.setAttribute('aria-busy', 'true');
  }
  showPrivacyRedactionError(null);
  // 请求期间关闭、重置或继续编辑过草稿，结果都已过期，不再应用也不报错。
  const current = () => privacyRedactionDraft === draft && formatPrivacyRedaction(draft) === value;
  let preview;
  try {
    preview = await fetchPrivacyRedactionPreview(value, '');
  } catch (err) {
    if (current()) showPrivacyRedactionError(err.message);
    return;
  } finally {
    if (applyButton) {
      applyButton.disabled = false;
      applyButton.removeAttribute('aria-busy');
    }
  }
  if (!current()) return;
  document.getElementById('privacy_redaction').value = value;
  updateEnabledSummary('privacy_redaction', value);
  renderPrivacyRedactionWarnings('privacyRedactionWarnings', preview?.warnings);
  setSettingInvalid('privacy_redaction', false);
  updateDirtyStatus();
  closePrivacyRedactionModal();
}

/**
 * @brief 将规则、拦截配置与预览操作绑定到当前编辑草稿。
 */
function bindPrivacyRedactionModal() {
  const modal = document.getElementById('privacyRedactionModal');
  if (!modal || modal.dataset.bound) return;
  modal.dataset.bound = '1';
  modal.addEventListener('click', event => {
    const button = event.target.closest('[data-action]');
    const action = button?.dataset.action;
    if (event.target === modal || action === 'close-privacy-redaction') closePrivacyRedactionModal();
    else if (action === 'apply-privacy-redaction') applyPrivacyRedaction();
    else if (action === 'privacy-tab') {
      if (button.getAttribute('aria-selected') !== 'true') selectPrivacyTab(button.dataset.privacyTab);
    } else if (action === 'test-privacy-redaction') runPrivacyRedactionTest();
    else if (action === 'reset-privacy-redaction') {
      renderPrivacyRedactionEditor(formatPrivacyRedaction(privacyRedactionDefaults));
    } else if (privacyRedactionDraft && !privacyRedactionLocked) {
      if (action === 'clear-privacy-conflicts') {
        const available = privacyBlockKinds(privacyRedactionDraft);
        privacyRedactionDraft.block_kinds = privacyRedactionDraft.block_kinds.filter(kind => available.has(kind));
        showPrivacyRedactionError(null);
        clearPrivacyRedactionTest();
        renderPrivacyModes();
      } else if (action === 'add-privacy-rule' && privacyRedactionDraft.rules.length < 32) {
        privacyRedactionDraft.rules.push({ kind: '', prefix: '', regex: '' });
        clearPrivacyRuleImport();
        renderPrivacyRedactionRules();
        document.getElementById('privacyRuleRows').querySelector('tr:last-child input')?.focus();
      } else if (action === 'remove-privacy-rule') {
        privacyRedactionDraft.rules.splice(Number(button.dataset.privacyIndex), 1);
        clearPrivacyRuleImport();
        renderPrivacyRedactionRules();
      } else if (action === 'preview-privacy-import') {
        previewPrivacyRuleImport();
      } else if (action === 'append-privacy-import' && privacyRuleImport && !document.getElementById('privacyAppendImport').disabled) {
        const { rules } = privacyRuleImport;
        privacyRedactionDraft.rules.push(...rules);
        const input = document.getElementById('privacyImportInput');
        input.value = '';
        clearPrivacyRuleImport();
        renderPrivacyRedactionRules();
        setPrivacyImportStatus(t('settings.privacyRedaction.importAppended', { count: rules.length }));
        input.focus();
      } else if (action === 'copy-privacy-rules') {
        copyPrivacyRules();
      }
    }
  });
  const updateDraft = event => {
    if (!privacyRedactionDraft || privacyRedactionLocked) return;
    const input = event.target;
    const field = input.dataset.privacyField;
    const ruleField = input.dataset.privacyRule;
    if (input.id === 'privacyTestInput') {
      privacyTestSample = input.value;
      clearPrivacyRedactionTest();
      syncPrivacyRedactionTestButton();
      return;
    }
    if (input.id === 'privacyImportInput') {
      clearPrivacyRuleImport();
      return;
    }
    showPrivacyRedactionError(null);
    if (ruleField) {
      privacyRedactionDraft.rules[Number(input.dataset.privacyIndex)][ruleField] = input.value;
      clearPrivacyRuleImport();
      if (ruleField === 'kind') renderPrivacyModes();
    } else if (field === 'words' || field === 'allow') {
      const entries = input.value.split(/\r?\n/).map(item => item.trim()).filter(Boolean);
      const hadEntries = privacyRedactionDraft[field].length > 0;
      privacyRedactionDraft[field] = entries;
      if (field === 'words' && hadEntries !== (entries.length > 0)) renderPrivacyModes();
      else updatePrivacyCount(field === 'words' ? 'Words' : 'Allow');
    } else if (field?.startsWith('kinds.')) {
      privacyRedactionDraft.kinds[field.slice(6)] = input.checked;
      renderPrivacyModes();
    } else if (field?.startsWith('mode.')) {
      updatePrivacyMode(input);
    } else if (field && typeof privacyRedactionDraft[field] === 'boolean') {
      privacyRedactionDraft[field] = input.checked;
      if (field === 'secrets' || field === 'personal') renderPrivacyModes();
    }
  };
  modal.addEventListener('input', event => {
    if (!['checkbox', 'radio'].includes(event.target.type)) updateDraft(event);
  });
  modal.addEventListener('change', event => {
    if (['checkbox', 'radio'].includes(event.target.type)) updateDraft(event);
  });
  modal.addEventListener('keydown', event => {
    if (event.key === 'Tab') trapModalFocus(modal, event);
    const current = event.target.dataset.privacyTab;
    if (!current || !['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(event.key)) return;
    event.preventDefault();
    const tabs = privacyTabs.filter(tab => !document.getElementById('privacyTab' + tab).disabled);
    const step = event.key === 'ArrowLeft' ? -1 : 1;
    const next = event.key === 'Home' ? tabs[0] : event.key === 'End' ? tabs.at(-1)
      : tabs[(tabs.indexOf(current) + step + tabs.length) % tabs.length];
    const button = document.getElementById('privacyTab' + next);
    button.focus();
    button.click();
  });
}

const runtimeMetricDomains = [
  {
    sourceKey: 'process',
    titleKey: 'settings.runtimeMetrics.group.process',
    descriptionKey: 'settings.runtimeMetrics.processNote',
    metrics: [
      { key: 'uptime_seconds', labelKey: 'settings.runtimeMetrics.metric.uptime', format: 'duration' },
      { key: 'concurrency_slots_in_use', labelKey: 'settings.runtimeMetrics.metric.concurrencySlotsInUse' },
      { key: 'max_concurrency', labelKey: 'settings.runtimeMetrics.metric.maxConcurrency' },
      { key: 'goroutines', labelKey: 'settings.runtimeMetrics.metric.goroutines' }
    ]
  },
  {
    sourceKey: 'process',
    titleKey: 'settings.runtimeMetrics.group.resources',
    descriptionKey: 'settings.runtimeMetrics.resourcesNote',
    metrics: [
      { key: 'cpu_usage_percent', labelKey: 'settings.runtimeMetrics.metric.cpuUsagePercent', format: 'percent' },
      { key: 'cpu_user_seconds', labelKey: 'settings.runtimeMetrics.metric.cpuUserSeconds', format: 'seconds' },
      { key: 'cpu_system_seconds', labelKey: 'settings.runtimeMetrics.metric.cpuSystemSeconds', format: 'seconds' },
      { key: 'rss_bytes', labelKey: 'settings.runtimeMetrics.metric.rssBytes', format: 'bytes', zeroUnavailable: true },
      { key: 'max_rss_bytes', labelKey: 'settings.runtimeMetrics.metric.maxRssBytes', format: 'bytes', zeroUnavailable: true },
      { key: 'heap_alloc_bytes', labelKey: 'settings.runtimeMetrics.metric.heapAllocBytes', format: 'bytes' },
      { key: 'heap_sys_bytes', labelKey: 'settings.runtimeMetrics.metric.heapSysBytes', format: 'bytes' },
      { key: 'gc_count', labelKey: 'settings.runtimeMetrics.metric.gcCount' },
      { key: 'gc_pause_total_ns', labelKey: 'settings.runtimeMetrics.metric.gcPauseTotal', format: 'durationNs' },
      { key: 'gc_cpu_percent', labelKey: 'settings.runtimeMetrics.metric.gcCpuPercent', format: 'percent' },
      { key: 'sse_framing_repairs', labelKey: 'settings.runtimeMetrics.metric.sseFramingRepairs' }
    ]
  },
  {
    sourceKey: 'http_proxy',
    titleKey: 'settings.runtimeMetrics.group.httpProxy',
    descriptionKey: 'settings.runtimeMetrics.httpProxyNote',
    metrics: [
      { key: 'active_requests', labelKey: 'settings.runtimeMetrics.metric.httpActiveRequests' },
      { key: 'completed_requests', labelKey: 'settings.runtimeMetrics.metric.httpCompletedRequests' },
      { key: 'non_error_responses', labelKey: 'settings.runtimeMetrics.metric.httpNonErrorResponses' },
      { key: 'client_error_responses', labelKey: 'settings.runtimeMetrics.metric.httpClientErrorResponses' },
      { key: 'server_error_responses', labelKey: 'settings.runtimeMetrics.metric.httpServerErrorResponses' },
      { key: 'streaming_requests', labelKey: 'settings.runtimeMetrics.metric.httpStreamingRequests' },
      { key: 'non_streaming_requests', labelKey: 'settings.runtimeMetrics.metric.httpNonStreamingRequests' },
      { key: 'request_body_bytes', labelKey: 'settings.runtimeMetrics.metric.httpRequestBodyBytes', format: 'bytes' },
      { key: 'response_body_bytes', labelKey: 'settings.runtimeMetrics.metric.httpResponseBodyBytes', format: 'bytes' }
    ]
  },
  {
    sourceKey: 'logs',
    titleKey: 'settings.runtimeMetrics.group.logs',
    descriptionKey: 'settings.runtimeMetrics.logsNote',
    metrics: [
      { key: 'backlog_entries', labelKey: 'settings.runtimeMetrics.metric.logBacklogEntries' },
      { key: 'queue_capacity_entries', labelKey: 'settings.runtimeMetrics.metric.logQueueCapacityEntries' },
      { key: 'dropped_entries', labelKey: 'settings.runtimeMetrics.metric.logDroppedEntries' },
      { key: 'persistence_failed_entries', labelKey: 'settings.runtimeMetrics.metric.logPersistenceFailedEntries' }
    ]
  },
  {
    sourceKey: 'privacy',
    titleKey: 'settings.runtimeMetrics.group.privacy',
    descriptionKey: 'settings.runtimeMetrics.privacyNote',
    metrics: [
      { key: 'enabled', labelKey: 'settings.runtimeMetrics.metric.privacyEnabled', format: 'boolean' },
      { key: 'masked_requests', labelKey: 'settings.runtimeMetrics.metric.privacyMaskedRequests' },
      { key: 'mask_avg_ns', labelKey: 'settings.runtimeMetrics.metric.privacyMaskAvg', format: 'durationNs', zeroUnavailable: true },
      { key: 'masked_secret', labelKey: 'settings.runtimeMetrics.metric.privacyMaskedSecret' },
      { key: 'masked_personal', labelKey: 'settings.runtimeMetrics.metric.privacyMaskedPersonal' },
      { key: 'masked_word', labelKey: 'settings.runtimeMetrics.metric.privacyMaskedWord' },
      { key: 'masked_custom', labelKey: 'settings.runtimeMetrics.metric.privacyMaskedCustom' },
      { key: 'restored_placeholders', labelKey: 'settings.runtimeMetrics.metric.privacyRestored' },
      { key: 'unrestored_placeholders', labelKey: 'settings.runtimeMetrics.metric.privacyUnrestored' },
      { key: 'unrecognized_marker_responses', labelKey: 'settings.runtimeMetrics.metric.privacyUnrecognizedMarkerResponses' },
      { key: 'blocked_requests', labelKey: 'settings.runtimeMetrics.metric.privacyBlocked' },
      { key: 'dictionary_scopes', labelKey: 'settings.runtimeMetrics.metric.privacyDictionaryScopes' },
      { key: 'dictionary_entries', labelKey: 'settings.runtimeMetrics.metric.privacyDictionaryEntries' },
      { key: 'dictionary_bytes', labelKey: 'settings.runtimeMetrics.metric.privacyDictionaryBytes', format: 'bytes' }
    ]
  },
  {
    sourceKey: 'storage',
    titleKey: 'settings.runtimeMetrics.group.storage',
    descriptionKey: 'settings.runtimeMetrics.storageNote',
    optional: true,
    metrics: [
      { key: 'primary_sync_pending', labelKey: 'settings.runtimeMetrics.metric.primarySyncPending' },
      { key: 'primary_sync_failures', labelKey: 'settings.runtimeMetrics.metric.primarySyncFailures' },
      { key: 'primary_sync_dropped', labelKey: 'settings.runtimeMetrics.metric.primarySyncDropped' },
      { key: 'sqlite_read_failures', labelKey: 'settings.runtimeMetrics.metric.sqliteReadFailures' },
      { key: 'analytics_reads_primary', labelKey: 'settings.runtimeMetrics.metric.analyticsReadsPrimary', format: 'boolean' },
      { key: 'primary_sync_last_success_unix_ms', labelKey: 'settings.runtimeMetrics.metric.primarySyncLastSuccess', format: 'unixMilliseconds' }
    ]
  }
];

const responsesRuntimeMetricGroups = [
  {
    titleKey: 'settings.runtimeMetrics.group.sessions',
    metrics: [
      { key: 'sessions', labelKey: 'settings.runtimeMetrics.metric.sessions' },
      { key: 'max_sessions', labelKey: 'settings.runtimeMetrics.metric.maxSessions' },
      { key: 'active_attachments', labelKey: 'settings.runtimeMetrics.metric.activeAttachments' }
    ]
  },
  {
    titleKey: 'settings.runtimeMetrics.group.downstream',
    metrics: [
      { key: 'downstream_connections', labelKey: 'settings.runtimeMetrics.metric.downstreamConnections' },
      { key: 'max_downstream_connections', labelKey: 'settings.runtimeMetrics.metric.maxDownstreamConnections' },
      { key: 'max_downstream_connections_per_token', labelKey: 'settings.runtimeMetrics.metric.maxDownstreamConnectionsPerToken' },
      { key: 'rejected_downstream_connections', labelKey: 'settings.runtimeMetrics.metric.rejectedDownstreamConnections' }
    ]
  },
  {
    titleKey: 'settings.runtimeMetrics.group.upstream',
    metrics: [
      { key: 'upstream_connections', labelKey: 'settings.runtimeMetrics.metric.upstreamConnections' },
      { key: 'upstream_handshakes', labelKey: 'settings.runtimeMetrics.metric.upstreamHandshakes' },
      { key: 'upstream_reuses', labelKey: 'settings.runtimeMetrics.metric.upstreamReuses' },
      { key: 'reconnects', labelKey: 'settings.runtimeMetrics.metric.reconnects' },
      { key: 'upstream_heartbeat_failures', labelKey: 'settings.runtimeMetrics.metric.upstreamHeartbeatFailures' },
      { key: 'upstream_queued_read_bytes', labelKey: 'settings.runtimeMetrics.metric.upstreamQueuedReadBytes', format: 'bytes' },
      { key: 'oldest_upstream_connection_seconds', labelKey: 'settings.runtimeMetrics.metric.oldestUpstreamConnection', format: 'duration' }
    ]
  },
  {
    titleKey: 'settings.runtimeMetrics.group.responsesEvents',
    metrics: [
      { key: 'ttl_expired', labelKey: 'settings.runtimeMetrics.metric.ttlExpired' },
      { key: 'capacity_rejected', labelKey: 'settings.runtimeMetrics.metric.capacityRejected' },
      { key: 'budget_rejected', labelKey: 'settings.runtimeMetrics.metric.budgetRejected' },
      { key: 'previous_response_misses', labelKey: 'settings.runtimeMetrics.metric.previousResponseMisses' }
    ]
  }
];

/**
 * @brief 绑定页面常驻按钮与搜索框事件
 * @note 按钮以 dataset.bound 防重复绑定；仅在页面初始化时调用一次
 */
function bindSettingsPageActions() {
  const saveAllBtn = document.getElementById('save-all-btn');
  if (saveAllBtn && !saveAllBtn.dataset.bound) {
    saveAllBtn.addEventListener('click', () => {
      saveAllSettings();
    });
    saveAllBtn.dataset.bound = '1';
  }

  document.getElementById('settings-search')?.addEventListener('input', applySettingsVisibility);
  settingsMobileLayout.addEventListener('change', applySettingsVisibility);

  const runtimeMetricsBtn = document.getElementById('runtime-metrics-btn');
  if (runtimeMetricsBtn && !runtimeMetricsBtn.dataset.bound) {
    runtimeMetricsBtn.addEventListener('click', openRuntimeMetricsModal);
    runtimeMetricsBtn.dataset.bound = '1';
  }

  const reasoningAutoBtn = document.getElementById('reasoning-auto-btn');
  if (reasoningAutoBtn && !reasoningAutoBtn.dataset.bound) {
    reasoningAutoBtn.addEventListener('click', event => openReasoningAutoModal(event.currentTarget));
    reasoningAutoBtn.dataset.bound = '1';
  }

  const privacyRedactionBtn = document.getElementById('privacy-redaction-btn');
  if (privacyRedactionBtn && !privacyRedactionBtn.dataset.bound) {
    privacyRedactionBtn.addEventListener('click', event => openPrivacyRedactionModal(event.currentTarget));
    privacyRedactionBtn.dataset.bound = '1';
  }

  const multimodalFallbackBtn = document.getElementById('model-multimodal-fallback-btn');
  if (multimodalFallbackBtn && !multimodalFallbackBtn.dataset.bound) {
    multimodalFallbackBtn.addEventListener('click', (event) => openMultimodalFallbackModal(event.currentTarget));
    multimodalFallbackBtn.dataset.bound = '1';
  }

  const customPricingBtn = document.getElementById('model-custom-pricing-btn');
  if (customPricingBtn && !customPricingBtn.dataset.bound) {
    customPricingBtn.addEventListener('click', (event) => openCustomPricingModal(event.currentTarget));
    customPricingBtn.dataset.bound = '1';
  }

  const refreshBtn = document.getElementById('refresh-runtime-metrics-btn');
  if (refreshBtn && !refreshBtn.dataset.bound) {
    refreshBtn.addEventListener('click', loadRuntimeMetrics);
    refreshBtn.dataset.bound = '1';
  }

  document.querySelectorAll('[data-action="close-runtime-metrics"]').forEach((btn) => {
    if (btn.dataset.bound) return;
    btn.addEventListener('click', closeRuntimeMetricsModal);
    btn.dataset.bound = '1';
  });

  const modal = document.getElementById('runtimeMetricsModal');
  if (modal && !modal.dataset.bound) {
    modal.addEventListener('click', (event) => {
      if (event.target === modal) closeRuntimeMetricsModal();
    });
    modal.dataset.bound = '1';
  }

  // Esc 挂在 document：点击弹窗空白处或聚焦元素被重渲染后焦点落到 body，弹窗自身收不到 keydown。
  // 弹窗内下拉框处理 Esc 时会 preventDefault，此时只收起下拉、不关弹窗。
  document.addEventListener('keydown', (event) => {
    if (event.key !== 'Escape' || event.defaultPrevented) return;
    // 弹窗上叠加的原生确认框自行处理 Esc，不连带关闭下层弹窗。
    if (document.querySelector('dialog[open]')) return;
    const close = settingsModalClosers.find(([id]) => document.getElementById(id)?.classList.contains('show'))?.[1];
    if (!close) return;
    event.preventDefault();
    close();
  });

  bindReasoningAutoModal();
  bindPrivacyRedactionModal();
  bindGlobalCooldownRulesModal();
  bindMultimodalFallbackModal();
  bindCustomPricingModal();
}

const settingsModalClosers = [
  ['runtimeMetricsModal', closeRuntimeMetricsModal],
  ['reasoningAutoModal', closeReasoningAutoModal],
  ['privacyRedactionModal', closePrivacyRedactionModal],
  ['customRulesModal', closeGlobalCooldownRulesModal],
  ['multimodalFallbackModal', closeMultimodalFallbackModal],
  ['customPricingModal', closeCustomPricingModal],
  ['adminSessionsModal', closeAdminSessionsModal]
];

function bindGlobalCooldownRulesModal() {
  const modal = document.getElementById('customRulesModal');
  if (!modal || modal.dataset.bound) return;

  modal.addEventListener('click', (event) => {
    if (event.target === modal) {
      closeGlobalCooldownRulesModal();
      return;
    }
    const button = event.target.closest('[data-action]');
    if (!button) return;
    const index = Number(button.dataset.cooldownDetectionIndex);
    switch (button.dataset.action) {
      case 'close-global-cooldown-rules':
        closeGlobalCooldownRulesModal();
        break;
      case 'apply-global-cooldown-rules':
        applyGlobalCooldownRules();
        break;
      case 'add-cooldown-detection-rule':
        window.addCooldownDetectionRule?.();
        break;
      case 'remove-cooldown-detection-rule':
        window.removeCooldownDetectionRule?.(index);
        break;
      case 'move-cooldown-detection-rule':
        window.moveCooldownDetectionRule?.(index, Number(button.dataset.cooldownDetectionDirection));
        break;
      case 'test-cooldown-detection-rules':
        window.testCooldownDetectionRules?.();
        break;
    }
  });
  modal.addEventListener('keydown', (event) => {
    if (event.key === 'Tab') trapModalFocus(modal, event);
  });
  modal.dataset.bound = '1';
}

function trapModalFocus(modal, event) {
  const focusable = Array.from(modal.querySelectorAll(
    'button:not([disabled]), input:not([disabled]):not([type="hidden"]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])'
  )).filter((element) => !element.hidden && element.offsetParent !== null);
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
}

function parseGlobalCooldownRules(value) {
  try {
    const parsed = JSON.parse(String(value || '{}'));
    return parsed && typeof parsed === 'object' && !Array.isArray(parsed) ? parsed : {};
  } catch (_) {
    return {};
  }
}

function globalCooldownRuleCount(value) {
  const parsed = parseGlobalCooldownRules(value);
  return Array.isArray(parsed.rules) ? parsed.rules.length : 0;
}

function updateGlobalCooldownRulesSummary(value) {
  const summary = document.getElementById('global-cooldown-rules-summary');
  if (!summary) return;
  summary.textContent = t('settings.globalCooldownRules.ruleCount', {
    count: globalCooldownRuleCount(value)
  });
}

function openGlobalCooldownRulesModal(trigger) {
  const modal = document.getElementById('customRulesModal');
  const input = document.getElementById(globalCooldownRulesSettingKey);
  if (!modal || !input || typeof window.resetCooldownDetectionState !== 'function') return;

  globalCooldownRulesPreviousFocus = trigger || document.activeElement;
  window.resetCooldownDetectionState(parseGlobalCooldownRules(input.value));
  window.beginCooldownDetectionDraft?.();
  document.querySelector('.app-container')?.setAttribute('inert', '');
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  modal.querySelector('.close-btn')?.focus();
}

function closeGlobalCooldownRulesModal() {
  const modal = document.getElementById('customRulesModal');
  if (!modal) return;

  window.discardCooldownDetectionDraft?.();
  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.querySelector('.app-container')?.removeAttribute('inert');
  if (globalCooldownRulesPreviousFocus?.isConnected) globalCooldownRulesPreviousFocus.focus();
  globalCooldownRulesPreviousFocus = null;
}

function applyGlobalCooldownRules() {
  if (!window.validateCooldownDetectionDraft?.()) return;
  if (!window.commitCooldownDetectionRules?.()) return;

  const input = document.getElementById(globalCooldownRulesSettingKey);
  if (!input) return;
  const payload = window.collectCooldownDetectionRulesForSubmit?.();
  input.value = JSON.stringify(payload || {});
  markChanged(input);
  updateGlobalCooldownRulesSummary(input.value);
  closeGlobalCooldownRulesModal();
}

// ===== 多模态回退模型映射编辑器 =====
// 草稿三段式：打开时从 hidden input 解析进 DOM，编辑只改对话框 DOM，
// 取消即丢弃；应用时才收集 DOM 写回 hidden input。

function parseMultimodalFallback(value) {
  try {
    const parsed = JSON.parse(String(value || '{}'));
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return [];
    return Object.entries(parsed).map(([from, to]) => ({ from, to: String(to ?? '') }));
  } catch (_) {
    return [];
  }
}

function multimodalFallbackCount(value) {
  return parseMultimodalFallback(value).length;
}

/**
 * @brief 以 enabled 字段为开关的功能模块及其卡片摘要元素 ID
 */
const enabledSummaryIDs = new Map([
  ['reasoning_auto', 'reasoning-auto-summary'],
  ['privacy_redaction', 'privacy-redaction-summary']
]);

/**
 * @brief 更新功能模块卡片上的启用状态摘要
 * @param key 系统设置键；非 enabledSummaryIDs 中的键直接忽略
 * @param value 编辑器格式的配置 JSON
 */
function updateEnabledSummary(key, value) {
  const summaryID = enabledSummaryIDs.get(key);
  const summary = summaryID && document.getElementById(summaryID);
  if (!summary) return;
  const config = key === 'reasoning_auto' ? parseReasoningAuto(value) : parsePrivacyRedaction(value);
  summary.textContent = t(config.enabled ? 'settings.features.enabled' : 'settings.features.disabled');
}

function updateMultimodalFallbackSummary(value) {
  const summary = document.getElementById('model-multimodal-fallback-summary');
  if (!summary) return;
  summary.textContent = t('settings.multimodalFallback.ruleCount', {
    count: multimodalFallbackCount(value)
  });
}

// 与后端 RoutingModelName 近似：剥掉尾部思考后缀（如 (max)）并统一小写，
// 仅用于编辑器的重复/自映射提示，权威校验在后端。
function normalizeModelKey(value) {
  return String(value || '').trim().toLowerCase().replace(/\s*\([^()]*\)\s*$/, '');
}

function multimodalFallbackOptionSources() {
  if (Array.isArray(multimodalFallbackModelOptions)) return multimodalFallbackModelOptions;
  // 加载失败时至少保留当前草稿里出现的模型，已配值不至于从下拉里消失。
  const seen = new Set();
  for (const row of multimodalFallbackDraft) {
    for (const name of [row.from, row.to]) {
      if (name) seen.add(name);
    }
  }
  return Array.from(seen).sort();
}

function multimodalFallbackOptionsHtml(selected) {
  const options = multimodalFallbackOptionSources();
  if (selected && !options.includes(selected)) options.unshift(selected);
  return options.map((name) => (
    `<option value="${escapeHtml(name)}"${name === selected ? ' selected' : ''}>${escapeHtml(name)}</option>`
  )).join('');
}

function renderMultimodalFallbackRow(pair) {
  return `
    <div class="multimodal-fallback-row">
      <select class="form-input multimodal-fallback-select" data-field="from" aria-label="${escapeHtml(t('settings.multimodalFallback.fromModel'))}">
        ${multimodalFallbackOptionsHtml(pair.from)}
      </select>
      <span class="multimodal-fallback-arrow" aria-hidden="true">&rarr;</span>
      <select class="form-input multimodal-fallback-select" data-field="to" aria-label="${escapeHtml(t('settings.multimodalFallback.fallbackModel'))}">
        ${multimodalFallbackOptionsHtml(pair.to)}
      </select>
      <button type="button" class="btn-icon multimodal-fallback-remove-btn" data-action="remove-multimodal-fallback-row"
        aria-label="${escapeHtml(t('settings.multimodalFallback.removeRow'))}">&times;</button>
    </div>`;
}

function renderMultimodalFallbackDraft() {
  const container = document.getElementById('multimodalFallbackRows');
  const empty = document.getElementById('multimodalFallbackEmpty');
  if (!container) return;
  container.innerHTML = multimodalFallbackDraft.map(renderMultimodalFallbackRow).join('');
  if (empty) empty.hidden = multimodalFallbackDraft.length > 0;
}

async function loadMultimodalFallbackModelOptions() {
  if (multimodalFallbackModelOptions !== null) return;
  try {
    const data = await fetchDataWithAuth('/admin/channels/filter-options?status=enabled');
    multimodalFallbackModelOptions = Array.isArray(data?.models) ? data.models : [];
  } catch (err) {
    console.error('加载模型候选失败:', err);
    multimodalFallbackModelOptions = [];
  }
}

function showMultimodalFallbackError(message) {
  const error = document.getElementById('multimodalFallbackError');
  if (!error) return;
  error.textContent = message || '';
  error.hidden = !message;
}

async function openMultimodalFallbackModal(trigger) {
  const modal = document.getElementById('multimodalFallbackModal');
  const input = document.getElementById(modelMultimodalFallbackSettingKey);
  if (!modal || !input) return;

  multimodalFallbackPreviousFocus = trigger || document.activeElement;
  multimodalFallbackDraft = parseMultimodalFallback(input.value);
  showMultimodalFallbackError(null);
  await loadMultimodalFallbackModelOptions();
  renderMultimodalFallbackDraft();
  document.querySelector('.app-container')?.setAttribute('inert', '');
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  modal.querySelector('.close-btn')?.focus();
}

function closeMultimodalFallbackModal() {
  const modal = document.getElementById('multimodalFallbackModal');
  if (!modal) return;

  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.querySelector('.app-container')?.removeAttribute('inert');
  if (multimodalFallbackPreviousFocus?.isConnected) multimodalFallbackPreviousFocus.focus();
  multimodalFallbackPreviousFocus = null;
  multimodalFallbackDraft = [];
}

function addMultimodalFallbackRow() {
  // 现有行的选择值由 DOM 持有；追加后会全量重绘，先把用户编辑同步回草稿，
  // 否则重绘会用打开弹窗时的旧值覆盖现有行。
  const container = document.getElementById('multimodalFallbackRows');
  if (container) multimodalFallbackDraft = collectMultimodalFallbackDraft();
  if (multimodalFallbackDraft.length >= maxMultimodalFallbackMappings) {
    showMultimodalFallbackError(t('settings.multimodalFallback.errorLimit', { max: maxMultimodalFallbackMappings }));
    return;
  }
  multimodalFallbackDraft.push({ from: '', to: '' });
  renderMultimodalFallbackDraft();
}

function removeMultimodalFallbackRow(row) {
  const container = document.getElementById('multimodalFallbackRows');
  if (container) multimodalFallbackDraft = collectMultimodalFallbackDraft();
  const index = Array.from(row.parentNode?.children || []).indexOf(row);
  if (index >= 0) multimodalFallbackDraft.splice(index, 1);
  row.remove();
  const empty = document.getElementById('multimodalFallbackEmpty');
  if (empty) empty.hidden = multimodalFallbackDraft.length > 0;
}

// 收集对话框 DOM 中的映射。select 值由 searchable-select 增强层同步回原生
// select（dispatchSelectionEvents），DOM 就是当前草稿的真源。
function collectMultimodalFallbackDraft() {
  const rows = [];
  const container = document.getElementById('multimodalFallbackRows');
  if (container) {
    container.querySelectorAll('.multimodal-fallback-row').forEach((row) => {
      rows.push({
        from: String(row.querySelector('select[data-field="from"]')?.value || '').trim(),
        to: String(row.querySelector('select[data-field="to"]')?.value || '').trim()
      });
    });
  }
  return rows;
}

function validateMultimodalFallbackRows(rows) {
  if (rows.length > maxMultimodalFallbackMappings) {
    return t('settings.multimodalFallback.errorLimit', { max: maxMultimodalFallbackMappings });
  }
  const seen = new Set();
  for (const row of rows) {
    if (!row.from || !row.to) return t('settings.multimodalFallback.errorBlank');
    const fromKey = normalizeModelKey(row.from);
    const toKey = normalizeModelKey(row.to);
    if (fromKey === toKey) return t('settings.multimodalFallback.errorSelf', { model: row.from });
    if (seen.has(fromKey)) return t('settings.multimodalFallback.errorDuplicate', { model: row.from });
    seen.add(fromKey);
  }
  return null;
}

async function applyMultimodalFallback() {
  const rows = collectMultimodalFallbackDraft();
  const error = validateMultimodalFallbackRows(rows);
  if (error) {
    showMultimodalFallbackError(error);
    return;
  }
  const mapping = {};
  for (const row of rows) mapping[row.from] = row.to;

  const value = JSON.stringify(mapping);
  if (value === originalSettings[modelMultimodalFallbackSettingKey]) {
    closeMultimodalFallbackModal();
    return;
  }

  const modal = document.getElementById('multimodalFallbackModal');
  const applyButton = modal?.querySelector('[data-action="apply-multimodal-fallback"]');
  if (applyButton?.disabled) return;
  if (applyButton) {
    applyButton.disabled = true;
    applyButton.setAttribute('aria-busy', 'true');
  }
  showMultimodalFallbackError(null);

  try {
    await fetchDataWithAuth('/admin/settings/batch', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ [modelMultimodalFallbackSettingKey]: value })
    });
    syncSettingState(modelMultimodalFallbackSettingKey, value);
    closeMultimodalFallbackModal();
    showSuccess(t('settings.msg.savedHot', { count: 1 }));
  } catch (err) {
    console.error('保存多模态回退映射异常:', err);
    showMultimodalFallbackError(t('settings.msg.saveFailed') + ': ' + err.message);
  } finally {
    if (applyButton) {
      applyButton.disabled = false;
      applyButton.removeAttribute('aria-busy');
    }
  }
}

function bindMultimodalFallbackModal() {
  const modal = document.getElementById('multimodalFallbackModal');
  if (!modal || modal.dataset.bound) return;

  modal.addEventListener('click', (event) => {
    if (event.target === modal) {
      closeMultimodalFallbackModal();
      return;
    }
    const button = event.target.closest('[data-action]');
    if (!button) return;
    switch (button.dataset.action) {
      case 'close-multimodal-fallback':
        closeMultimodalFallbackModal();
        break;
      case 'apply-multimodal-fallback':
        applyMultimodalFallback();
        break;
      case 'add-multimodal-fallback-row':
        addMultimodalFallbackRow();
        break;
      case 'remove-multimodal-fallback-row':
        removeMultimodalFallbackRow(button.closest('.multimodal-fallback-row'));
        break;
    }
  });
  modal.addEventListener('keydown', (event) => {
    if (event.key === 'Tab') trapModalFocus(modal, event);
  });
  modal.dataset.bound = '1';
}

// ===== 自定义模型价格编辑器 =====
// 价格设置在这里以结构化表格编辑，提交时仍复用 model_custom_pricing 设置接口。

const customPricingFieldLabelKeys = {
  input_price: 'settings.customPricing.inputPrice',
  output_price: 'settings.customPricing.outputPrice',
  cache_read_price: 'settings.customPricing.cacheReadPrice',
  cache_write_price: 'settings.customPricing.cacheWritePrice',
  cache_write_price_high: 'settings.customPricing.cacheWritePriceHigh',
  cache_write_12h_price: 'settings.customPricing.cacheWrite12hPrice',
  cache_write_12h_price_high: 'settings.customPricing.cacheWrite12hPriceHigh',
  cache_read_price_high: 'settings.customPricing.cacheReadPriceHigh',
  input_price_high: 'settings.customPricing.inputPriceHigh',
  output_price_high: 'settings.customPricing.outputPriceHigh'
};

function parseCustomPricing(value) {
  try {
    const parsed = JSON.parse(String(value || '{}'));
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return [];
    return Object.entries(parsed).map(([model, pricing]) => ({
      model,
      pricing: pricing && typeof pricing === 'object' && !Array.isArray(pricing) ? pricing : {}
    }));
  } catch (_) {
    return [];
  }
}

function updateCustomPricingSummary(value) {
  const summary = document.getElementById('model-custom-pricing-summary');
  if (!summary) return;
  summary.textContent = t('settings.customPricing.modelCount', {
    count: parseCustomPricing(value).length
  });
}

function customPricingDisplayNumber(value) {
  if (typeof value !== 'number' || !Number.isFinite(value)) return '';
  return String(value);
}

function customPricingNumberControl(field, value) {
  const label = escapeHtml(t(customPricingFieldLabelKeys[field] || field));
  return `<input type="number" class="form-input custom-pricing-number" data-cp-field="${field}"
    min="0" step="any" inputmode="decimal"
    value="${escapeHtml(customPricingDisplayNumber(value))}"
    aria-label="${label}" title="${label}">`;
}

// 桌面端由表头标注列；移动端卡片布局没有表头，靠 data-mobile-label 显示字段名。
function customPricingNumberCell(field, value) {
  const label = escapeHtml(t(customPricingFieldLabelKeys[field] || field));
  return `<td data-mobile-label="${label}">${customPricingNumberControl(field, value)}</td>`;
}

function renderCustomPricingModel(entry, modelIndex) {
  const pricing = entry.pricing || {};
  const highContextDescription = escapeHtml(t('settings.customPricing.highContextDescription'));

  // 高上下文价与基础价同列同序，标签由表头承担。
  // 关键：输入框必须落在真正的 <td> 里，列宽由表格列算法统一决定。
  // 用 grid/flex 容器会算出与列宽无关的宽度，两行输入框永远对不齐。
  const highContextCells = customPricingHighContextFields
    .map((field) => customPricingNumberCell(field, pricing[field]))
    .join('');
  // 高上下文价多数模型用不到：无值时折叠，有值时展开，避免每个模型都占两行空输入。
  const highExpanded = customPricingHighContextFields.some((field) => typeof pricing[field] === 'number');

  return `
    <tr class="custom-pricing-model-row mobile-card-row" data-model-index="${modelIndex}">
      <td class="mobile-card-no-label">
        <div class="custom-pricing-model-cell">
          <input type="text" class="form-input custom-pricing-model-id-input" data-cp-field="model_id" value="${escapeHtml(entry.model || '')}" spellcheck="false" required aria-label="${escapeHtml(t('settings.customPricing.modelId'))}" title="${escapeHtml(t('settings.customPricing.modelId'))}">
          <span class="custom-pricing-model-status" data-cp-status role="status" hidden></span>
          <button type="button" class="custom-pricing-high-toggle" data-action="toggle-custom-pricing-high" aria-expanded="${highExpanded}" title="${highContextDescription}">${escapeHtml(t('settings.customPricing.highContextPricing'))}</button>
        </div>
      </td>
      ${customPricingNumberCell('input_price', pricing.input_price)}
      ${customPricingNumberCell('output_price', pricing.output_price)}
      ${customPricingNumberCell('cache_read_price', pricing.cache_read_price)}
      ${customPricingNumberCell('cache_write_price', pricing.cache_write_price)}
      ${customPricingNumberCell('cache_write_12h_price', pricing.cache_write_12h_price)}
      <td class="mobile-card-no-label"><button type="button" class="btn-icon" data-action="remove-custom-pricing-model" data-model-index="${modelIndex}" aria-label="${escapeHtml(t('settings.customPricing.removeModel'))}">&times;</button></td>
    </tr>
    <tr class="custom-pricing-high-row mobile-card-row" data-model-index="${modelIndex}"${highExpanded ? '' : ' data-collapsed'}>
      <td class="mobile-empty-cell"></td>
      ${highContextCells}
      <td class="mobile-empty-cell"></td>
    </tr>`;
}

function readCustomPricingNumber(input) {
  const value = String(input?.value ?? '').trim();
  if (value === '') return null;
  const number = Number(value);
  return Number.isFinite(number) ? number : NaN;
}

// 一个模型占两行：基础价行 + 高上下文值行。
// 两行靠 data-model-index 配对，不再靠 nextElementSibling 猜位置——
// 行数或顺序一变，猜测就会静默错位（漏读价格、删错行）。
function customPricingHighRow(modelRow) {
  const index = modelRow?.dataset.modelIndex;
  if (index === undefined) return null;
  for (let row = modelRow.nextElementSibling; row; row = row.nextElementSibling) {
    // 本组两行相邻且 index 相同；遇到下个模型的行说明本组已结束。
    if (row.dataset.modelIndex !== index) break;
    if (row.classList.contains('custom-pricing-high-row')) return row;
  }
  return null;
}

function toggleCustomPricingHighRow(button) {
  const high = customPricingHighRow(button.closest('.custom-pricing-model-row'));
  if (!high) return;
  const expanded = button.getAttribute('aria-expanded') !== 'true';
  button.setAttribute('aria-expanded', String(expanded));
  high.toggleAttribute('data-collapsed', !expanded);
  if (expanded) high.querySelector('input')?.focus();
}

function collectCustomPricingEntries() {
  const entries = [];
  document.querySelectorAll('#customPricingRows .custom-pricing-model-row').forEach((row) => {
    const high = customPricingHighRow(row);
    const pricing = {};
    for (const field of customPricingBasicFields) {
      const value = readCustomPricingNumber(row.querySelector(`[data-cp-field="${field}"]`));
      if (value !== null) pricing[field] = value;
    }
    if (high) {
      for (const field of customPricingHighContextFields) {
        const value = readCustomPricingNumber(high.querySelector(`[data-cp-field="${field}"]`));
        if (value !== null) pricing[field] = value;
      }
    }
    entries.push({
      model: String(row.querySelector('[data-cp-field="model_id"]')?.value || '').trim(),
      pricing
    });
  });
  return entries;
}

function validateCustomPricingEntries(entries) {
  if (entries.length > maxCustomPricingModels) {
    return t('settings.validation.customPricingModelLimit', { max: maxCustomPricingModels });
  }
  const seen = new Set();
  const validID = /^[a-z0-9][a-z0-9._:/-]*$/;
  for (const entry of entries) {
    const id = entry.model.toLowerCase();
    if (!validID.test(id) || /\s/.test(id)) return t('settings.validation.customPricingModelID');
    if (seen.has(id)) return t('settings.validation.customPricingModelID');
    if (customPricingTieredModels.has(id)) return t('settings.validation.customPricingTiered', { model: entry.model });
    seen.add(id);
  }
  const payload = {};
  for (const entry of entries) payload[entry.model] = entry.pricing;
  return validateCustomPricingInput(JSON.stringify(payload));
}

function customPricingEntriesToJSON(entries) {
  const payload = {};
  for (const entry of entries) payload[entry.model] = entry.pricing;
  return JSON.stringify(payload);
}

function canonicalizeCustomPricing(value) {
  if (Array.isArray(value)) return value.map(canonicalizeCustomPricing);
  if (value && typeof value === 'object') {
    return Object.keys(value).sort().reduce((result, key) => {
      result[key] = canonicalizeCustomPricing(value[key]);
      return result;
    }, {});
  }
  return value;
}

function customPricingEquivalent(first, second) {
  const toMap = (value) => parseCustomPricing(value).reduce((result, entry) => {
    result[entry.model.trim().toLowerCase()] = canonicalizeCustomPricing(entry.pricing);
    return result;
  }, {});
  return JSON.stringify(canonicalizeCustomPricing(toMap(first))) === JSON.stringify(canonicalizeCustomPricing(toMap(second)));
}

function renderCustomPricingDraft() {
  const rows = document.getElementById('customPricingRows');
  const empty = document.getElementById('customPricingEmpty');
  if (!rows) return;
  rows.innerHTML = customPricingDraft.map(renderCustomPricingModel).join('');
  if (empty) empty.hidden = customPricingDraft.length > 0;
  applyCustomPricingFilter();
}

function applyCustomPricingFilter() {
  const search = document.getElementById('customPricingSearch');
  if (search) customPricingModelFilter = String(search.value || '').trim().toLowerCase();
  document.querySelectorAll('#customPricingRows .custom-pricing-model-row').forEach((row) => {
    const model = String(row.querySelector('[data-cp-field="model_id"]')?.value || '').toLowerCase();
    const hidden = customPricingModelFilter !== '' && !model.includes(customPricingModelFilter);
    const high = customPricingHighRow(row);
    row.hidden = hidden;
    if (high) high.hidden = hidden;
  });
}

function setCustomPricingModelStatus(row, message, state = '') {
  const status = row?.querySelector('[data-cp-status]');
  if (!status) return;
  status.textContent = message || '';
  status.hidden = !message;
  status.dataset.state = state;
}

async function loadCustomPricingDefaults(input) {
  const row = input?.closest('.custom-pricing-model-row');
  const modelID = String(input?.value || '').trim().toLowerCase();
  if (!row || !modelID || row.dataset.defaultModelId === modelID) return;

  const modelIndex = Number(row.dataset.modelIndex);
  const entries = collectCustomPricingEntries();
  const entry = entries[modelIndex];
  if (!entry) return;
  row.dataset.defaultModelId = modelID;

  // 已有值时不自动改写，避免覆盖用户正在编辑的配置。
  if (Object.keys(entry.pricing || {}).length > 0) return;

  setCustomPricingModelStatus(row, t('settings.customPricing.loadingDefaults'), 'loading');
  try {
    const result = await fetchDataWithAuth(`/admin/model-pricing?model=${encodeURIComponent(modelID)}`);
    if (!row.isConnected || String(row.querySelector('[data-cp-field="model_id"]')?.value || '').trim().toLowerCase() !== modelID) return;
    if (!result?.found || !result.pricing || typeof result.pricing !== 'object') {
      setCustomPricingModelStatus(row, t('settings.customPricing.defaultNotFound'), 'empty');
      return;
    }
    const latestEntries = collectCustomPricingEntries();
    if (latestEntries[modelIndex] && Object.keys(latestEntries[modelIndex].pricing || {}).length > 0) {
      setCustomPricingModelStatus(row, '', '');
      return;
    }

    // 系统分层定价（Qwen 全系价格只存在分层表里）无法用自定义价格完整表达，
    // 预填会丢掉中间档导致静默少计费，这里拒绝预填并保留系统价格。
    const systemTiers = result.pricing.token_pricing_tiers;
    if (Array.isArray(systemTiers) && systemTiers.length > 0) {
      customPricingTieredModels.add(modelID);
      setCustomPricingModelStatus(row, t('settings.customPricing.tieredNotOverridable'), 'empty');
      return;
    }

    latestEntries[modelIndex].pricing = projectCustomPricingDefaults(result.pricing);
    customPricingDraft = latestEntries;
    renderCustomPricingDraft();
    const renderedRow = document.querySelector(`#customPricingRows .custom-pricing-model-row[data-model-index="${modelIndex}"]`);
    setCustomPricingModelStatus(renderedRow, t('settings.customPricing.defaultLoaded'), 'success');
    renderedRow?.querySelector('[data-cp-field="model_id"]')?.focus();
  } catch (err) {
    console.warn('加载系统模型价格失败:', err);
    if (row.isConnected) setCustomPricingModelStatus(row, t('settings.customPricing.defaultLoadFailed'), 'error');
  }
}

function showCustomPricingError(message) {
  const error = document.getElementById('customPricingError');
  if (!error) return;
  error.textContent = message || '';
  error.hidden = !message;
}

function openCustomPricingModal(trigger) {
  const modal = document.getElementById('customPricingModal');
  const input = document.getElementById(modelCustomPricingSettingKey);
  if (!modal || !input) return;
  customPricingPreviousFocus = trigger || document.activeElement;
  customPricingDraft = parseCustomPricing(input.value);
  customPricingModelFilter = '';
  customPricingTieredModels.clear();
  const search = document.getElementById('customPricingSearch');
  if (search) search.value = '';
  showCustomPricingError(null);
  renderCustomPricingDraft();
  document.querySelector('.app-container')?.setAttribute('inert', '');
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  modal.querySelector('.close-btn')?.focus();
}

function closeCustomPricingModal() {
  const modal = document.getElementById('customPricingModal');
  if (!modal) return;
  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.querySelector('.app-container')?.removeAttribute('inert');
  if (customPricingPreviousFocus?.isConnected) customPricingPreviousFocus.focus();
  customPricingPreviousFocus = null;
  customPricingDraft = [];
}

function addCustomPricingModel() {
  const search = document.getElementById('customPricingSearch');
  if (search && search.value) {
    search.value = '';
    customPricingModelFilter = '';
  }
  customPricingDraft = collectCustomPricingEntries();
  if (customPricingDraft.length >= maxCustomPricingModels) {
    showCustomPricingError(t('settings.validation.customPricingModelLimit', { max: maxCustomPricingModels }));
    return;
  }
  customPricingDraft.push({ model: '', pricing: {} });
  renderCustomPricingDraft();
  const modelRows = document.querySelectorAll('#customPricingRows .custom-pricing-model-row');
  modelRows[modelRows.length - 1]?.querySelector('[data-cp-field="model_id"]')?.focus();
}

function removeCustomPricingModel(button) {
  const row = button?.closest('.custom-pricing-model-row');
  if (!row) return;
  const high = customPricingHighRow(row);
  row.remove();
  high?.remove();
  customPricingDraft = collectCustomPricingEntries();
  renderCustomPricingDraft();
}

async function applyCustomPricing() {
  const entries = collectCustomPricingEntries();
  const validationError = validateCustomPricingEntries(entries);
  if (validationError) {
    showCustomPricingError(validationError);
    return;
  }
  const value = customPricingEntriesToJSON(entries);
  const current = document.getElementById(modelCustomPricingSettingKey)?.value || '{}';
  if (customPricingEquivalent(current, value)) {
    closeCustomPricingModal();
    return;
  }

  const modal = document.getElementById('customPricingModal');
  const applyButton = modal?.querySelector('[data-action="apply-custom-pricing"]');
  if (applyButton?.disabled) return;
  if (applyButton) {
    applyButton.disabled = true;
    applyButton.setAttribute('aria-busy', 'true');
  }
  showCustomPricingError(null);
  try {
    await fetchDataWithAuth('/admin/settings/batch', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ [modelCustomPricingSettingKey]: value })
    });
    syncSettingState(modelCustomPricingSettingKey, value);
    closeCustomPricingModal();
    showSuccess(t('settings.msg.savedHot', { count: 1 }));
  } catch (err) {
    console.error('保存自定义模型价格异常:', err);
    showCustomPricingError(t('settings.msg.saveFailed') + ': ' + err.message);
  } finally {
    if (applyButton) {
      applyButton.disabled = false;
      applyButton.removeAttribute('aria-busy');
    }
  }
}

function bindCustomPricingModal() {
  const modal = document.getElementById('customPricingModal');
  if (!modal || modal.dataset.bound) return;
  modal.addEventListener('click', (event) => {
    if (event.target === modal) {
      closeCustomPricingModal();
      return;
    }
    const button = event.target.closest('[data-action]');
    if (!button) return;
    switch (button.dataset.action) {
      case 'close-custom-pricing': closeCustomPricingModal(); break;
      case 'apply-custom-pricing': applyCustomPricing(); break;
      case 'add-custom-pricing-model': addCustomPricingModel(); break;
      case 'remove-custom-pricing-model': removeCustomPricingModel(button); break;
      case 'toggle-custom-pricing-high': toggleCustomPricingHighRow(button); break;
    }
  });
  modal.addEventListener('input', (event) => {
    if (event.target.id === 'customPricingSearch' || event.target.matches('[data-cp-field="model_id"]')) applyCustomPricingFilter();
  });
  modal.addEventListener('focusout', (event) => {
    if (event.target.matches('[data-cp-field="model_id"]')) loadCustomPricingDefaults(event.target);
  });
  modal.addEventListener('keydown', (event) => {
    if (event.key === 'Enter' && event.target.matches('[data-cp-field="model_id"]')) {
      event.preventDefault();
      loadCustomPricingDefaults(event.target);
      return;
    }
    if (event.key === 'Tab') trapModalFocus(modal, event);
  });
  modal.dataset.bound = '1';
}

function openRuntimeMetricsModal() {
  const modal = document.getElementById('runtimeMetricsModal');
  if (!modal) return;

  runtimeMetricsPreviousFocus = document.activeElement;
  modal.classList.add('show');
  modal.setAttribute('aria-hidden', 'false');
  modal.querySelector('.close-btn')?.focus();
  loadRuntimeMetrics();
  if (runtimeMetricsRefreshTimer === null) {
    runtimeMetricsRefreshTimer = setInterval(() => loadRuntimeMetrics({ silent: true }), RUNTIME_METRICS_REFRESH_MS);
  }
}

function closeRuntimeMetricsModal() {
  const modal = document.getElementById('runtimeMetricsModal');
  if (!modal) return;

  if (runtimeMetricsRefreshTimer !== null) {
    clearInterval(runtimeMetricsRefreshTimer);
    runtimeMetricsRefreshTimer = null;
  }
  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  if (runtimeMetricsPreviousFocus?.isConnected) runtimeMetricsPreviousFocus.focus();
  runtimeMetricsPreviousFocus = null;
}

function normalizeRuntimeMetric(value) {
  if (value === null || value === undefined || value === '') return null;
  const numeric = Number(value);
  return Number.isFinite(numeric) && numeric >= 0 ? numeric : null;
}

function runtimeMetricsLocale() {
  return window.i18n?.getLocale?.() || document.documentElement.lang || 'zh-CN';
}

function formatRuntimeInteger(value) {
  const numeric = normalizeRuntimeMetric(value);
  if (numeric === null) return '—';
  return new Intl.NumberFormat(runtimeMetricsLocale(), { maximumFractionDigits: 0 }).format(numeric);
}

function formatRuntimeDecimal(value, maximumFractionDigits = 1) {
  return new Intl.NumberFormat(runtimeMetricsLocale(), { maximumFractionDigits }).format(value);
}

function formatRuntimeBytes(value) {
  const numeric = normalizeRuntimeMetric(value);
  if (numeric === null) return '—';

  const units = ['B', 'KiB', 'MiB', 'GiB', 'TiB'];
  let unitIndex = 0;
  let amount = numeric;
  while (amount >= 1024 && unitIndex < units.length - 1) {
    amount /= 1024;
    unitIndex++;
  }
  const digits = unitIndex === 0 ? 0 : 1;
  return `${formatRuntimeDecimal(amount, digits)} ${units[unitIndex]}`;
}

function formatRuntimeDuration(value) {
  const numeric = normalizeRuntimeMetric(value);
  if (numeric === null) return '—';

  const seconds = Math.round(numeric);
  const hours = Math.floor(seconds / 3600);
  const minutes = Math.floor((seconds % 3600) / 60);
  if (hours > 0) return t('common.timeHM', { h: hours, m: minutes });
  if (minutes > 0) return t('common.timeMS', { m: minutes, s: seconds % 60 });
  return t('common.timeS', { s: seconds });
}

function formatRuntimeBoolean(value) {
  if (typeof value !== 'boolean') return '—';
  return t(value ? 'common.yes' : 'common.no');
}

function formatRuntimeTimestamp(value) {
  const numeric = normalizeRuntimeMetric(value);
  if (numeric === null || numeric <= 0) return '—';
  const date = new Date(numeric);
  return Number.isNaN(date.getTime()) ? '—' : date.toLocaleString(runtimeMetricsLocale());
}

function formatRuntimePercent(value) {
  const numeric = normalizeRuntimeMetric(value);
  if (numeric === null) return '—';
  return `${formatRuntimeDecimal(numeric, 1)}%`;
}

function formatRuntimeSeconds(value) {
  const numeric = normalizeRuntimeMetric(value);
  if (numeric === null) return '—';
  if (numeric < 60) return t('common.timeS', { s: formatRuntimeDecimal(numeric, 1) });
  return formatRuntimeDuration(numeric);
}

function formatRuntimeDurationNs(value) {
  const numeric = normalizeRuntimeMetric(value);
  if (numeric === null) return '—';
  if (numeric < 1e6) return `${formatRuntimeDecimal(numeric / 1e3, 1)} µs`;
  if (numeric < 1e9) return `${formatRuntimeDecimal(numeric / 1e6, 1)} ms`;
  return formatRuntimeDuration(numeric / 1e9);
}

function formatRuntimeMetric(metric, stats) {
  if (metric.zeroUnavailable && normalizeRuntimeMetric(stats[metric.key]) === 0) return '—';
  if (metric.format === 'bytes') return formatRuntimeBytes(stats[metric.key]);
  if (metric.format === 'duration') return formatRuntimeDuration(stats[metric.key]);
  if (metric.format === 'seconds') return formatRuntimeSeconds(stats[metric.key]);
  if (metric.format === 'durationNs') return formatRuntimeDurationNs(stats[metric.key]);
  if (metric.format === 'percent') return formatRuntimePercent(stats[metric.key]);
  if (metric.format === 'boolean') return formatRuntimeBoolean(stats[metric.key]);
  if (metric.format === 'unixMilliseconds') return formatRuntimeTimestamp(stats[metric.key]);
  if (metric.format === 'text') {
    const value = stats[metric.key];
    return value === null || value === undefined || String(value).trim() === '' ? '—' : String(value);
  }
  return formatRuntimeInteger(stats[metric.key]);
}

function renderRuntimeMetricCard(metric, stats) {
  return `
    <div class="runtime-metric-card" title="${escapeHtml(metric.key)}">
      <span class="runtime-metric-label">${escapeHtml(t(metric.labelKey))}</span>
      <strong class="runtime-metric-value">${escapeHtml(formatRuntimeMetric(metric, stats))}</strong>
    </div>`;
}

function renderRuntimeMetricDomain(domain, payload) {
  const stats = payload[domain.sourceKey];
  if (!stats || typeof stats !== 'object' || Array.isArray(stats)) {
    return domain.optional ? '' : `
      <section class="runtime-metrics-section">
        <div class="runtime-metrics-section-header">
          <h3>${escapeHtml(t(domain.titleKey))}</h3>
        </div>
        <p class="runtime-metrics-note">${escapeHtml(t('settings.runtimeMetrics.groupUnavailable'))}</p>
      </section>`;
  }
  return `
    <section class="runtime-metrics-section">
      <div class="runtime-metrics-section-header">
        <h3>${escapeHtml(t(domain.titleKey))}</h3>
      </div>
      <p class="runtime-metrics-section-description">${escapeHtml(t(domain.descriptionKey))}</p>
      <div class="runtime-metrics-grid">
        ${domain.metrics.map((metric) => renderRuntimeMetricCard(metric, stats)).join('')}
      </div>
    </section>`;
}

function renderRuntimeMetricGroup(group, stats) {
  return `
    <section class="runtime-metrics-subsection">
      <div class="runtime-metrics-subsection-header">
        <h4>${escapeHtml(t(group.titleKey))}</h4>
      </div>
      <div class="runtime-metrics-grid">
        ${group.metrics.map((metric) => renderRuntimeMetricCard(metric, stats)).join('')}
      </div>
    </section>`;
}

function renderTranscriptUsage(stats) {
  const used = normalizeRuntimeMetric(stats.transcript_bytes);
  const budget = normalizeRuntimeMetric(stats.max_transcript_bytes);
  const percent = used !== null && budget !== null && budget > 0
    ? (used / budget) * 100
    : null;

  let state = 'unavailable';
  if (percent !== null) {
    if (percent > 100) state = 'exceeded';
    else if (percent >= 80) state = 'warning';
    else state = 'normal';
  }

  const stateLabel = t(`settings.runtimeMetrics.transcriptStatus.${state}`);
  const percentLabel = percent === null ? '—' : `${formatRuntimeDecimal(percent, 1)}%`;
  const progressValue = percent === null ? 0 : Math.min(100, Math.max(0, percent));
  const progressAria = percent === null
    ? ''
    : `aria-valuenow="${Math.round(progressValue)}"`;

  return `
    <section class="runtime-transcript-card">
      <div class="runtime-metrics-subsection-header">
        <h4>${escapeHtml(t('settings.runtimeMetrics.group.transcript'))}</h4>
        <span class="runtime-transcript-status runtime-transcript-status--${state}">${escapeHtml(stateLabel)}</span>
      </div>
      <div class="runtime-transcript-summary">
        <strong>${escapeHtml(formatRuntimeBytes(used))} / ${escapeHtml(formatRuntimeBytes(budget))}</strong>
        <span>${escapeHtml(percentLabel)}</span>
      </div>
      <div class="runtime-transcript-progress" role="progressbar" aria-label="${escapeHtml(t('settings.runtimeMetrics.group.transcript'))}" aria-valuemin="0" aria-valuemax="100" ${progressAria}>
        <span class="runtime-transcript-progress-bar runtime-transcript-progress-bar--${state}" style="width: ${progressValue}%"></span>
      </div>
      <div class="runtime-transcript-details">
        <span><b>${escapeHtml(t('settings.runtimeMetrics.metric.transcriptBytes'))}: ${escapeHtml(formatRuntimeBytes(used))}</b><code>transcript_bytes</code></span>
        <span><b>${escapeHtml(t('settings.runtimeMetrics.metric.maxTranscriptBytes'))}: ${escapeHtml(formatRuntimeBytes(budget))}</b><code>max_transcript_bytes</code></span>
      </div>
      <p class="runtime-metrics-note">${escapeHtml(t('settings.runtimeMetrics.transcriptNote'))}</p>
    </section>`;
}

function renderRuntimeMetrics(stats) {
  const content = document.getElementById('runtime-metrics-content');
  if (!content) return;

  const domains = runtimeMetricDomains.map((domain) => renderRuntimeMetricDomain(domain, stats)).join('');
  const responses = stats.responses_websocket;
  let responsesSection = '';
  if (responses && typeof responses === 'object' && !Array.isArray(responses)) {
    const groups = responsesRuntimeMetricGroups.map((group) => renderRuntimeMetricGroup(group, responses)).join('');
    responsesSection = `
    <section class="runtime-metrics-section runtime-responses-section">
      <div class="runtime-metrics-section-header">
        <h3>${escapeHtml(t('settings.runtimeMetrics.group.responses'))}</h3>
      </div>
      <p class="runtime-metrics-section-description">${escapeHtml(t('settings.runtimeMetrics.responsesNote'))}</p>
      ${renderTranscriptUsage(responses)}
      ${groups}
      <p class="runtime-metrics-note runtime-metrics-note--footer">${escapeHtml(t('settings.runtimeMetrics.cumulativeNote'))}</p>
    </section>`;
  }

  content.innerHTML = `
    ${domains}
    ${responsesSection}`;
}

function renderRuntimeMetricsLoading() {
  const content = document.getElementById('runtime-metrics-content');
  if (!content) return;
  content.innerHTML = `
    <div class="runtime-metrics-message">
      <span class="loading-spinner" aria-hidden="true"></span>
      <span>${escapeHtml(t('settings.runtimeMetrics.loading'))}</span>
    </div>`;
}

function renderRuntimeMetricsError(error) {
  const content = document.getElementById('runtime-metrics-content');
  if (!content) return;
  const message = error?.message || t('settings.runtimeMetrics.loadFailed');
  content.innerHTML = `
    <div class="runtime-metrics-message runtime-metrics-message--error" role="alert">
      <strong>${escapeHtml(t('settings.runtimeMetrics.loadFailed'))}</strong>
      <span>${escapeHtml(message)}</span>
    </div>`;
}

async function loadRuntimeMetrics(options) {
  if (runtimeMetricsLoading) return;
  // 手动刷新按钮的 click 事件会把 MouseEvent 传进来,此时 silent 恒为 false
  const silent = options?.silent === true;

  const content = document.getElementById('runtime-metrics-content');
  const refreshBtn = document.getElementById('refresh-runtime-metrics-btn');
  const updatedAt = document.getElementById('runtime-metrics-updated-at');
  runtimeMetricsLoading = true;
  if (content) content.setAttribute('aria-busy', 'true');
  if (!silent) {
    if (refreshBtn) refreshBtn.disabled = true;
    if (updatedAt) updatedAt.textContent = '';
    renderRuntimeMetricsLoading();
  }

  try {
    const data = await fetchDataWithAuth('/admin/runtime-metrics');
    if (!data || typeof data !== 'object' || Array.isArray(data)) {
      throw new Error(t('settings.runtimeMetrics.invalidResponse'));
    }

    renderRuntimeMetrics(data);
    if (updatedAt) {
      const time = new Date().toLocaleString(runtimeMetricsLocale());
      updatedAt.textContent = t('settings.runtimeMetrics.updatedAt', { time });
    }
  } catch (error) {
    console.error('Failed to load runtime metrics:', error);
    renderRuntimeMetricsError(error);
  } finally {
    runtimeMetricsLoading = false;
    if (content) content.setAttribute('aria-busy', 'false');
    if (refreshBtn) refreshBtn.disabled = false;
  }
}

/**
 * @brief 仅在全部前置开关启用时才起作用的设置
 * @details 前置开关关闭时对应行置灰提示，但仍可编辑以便预先配置。
 */
const settingDependencies = new Map([
  ...['enable_ttfb_score', 'health_min_confident_sample', 'health_score_update_interval', 'health_score_window_minutes',
    'success_rate_penalty_weight'].map((key) => [key, ['enable_health_score']]),
  ...['ttfb_max_slow_ratio', 'ttfb_min_confident_sample', 'ttfb_penalty_weight']
    .map((key) => [key, ['enable_health_score', 'enable_ttfb_score']]),
  ['debug_log_retention_minutes', ['debug_log_enabled']]
]);

function isModalSettingKey(key) {
  return key === 'reasoning_auto' || hotReloadSettingKeys.has(key);
}

function settingEffectMode(key) {
  return hotReloadSettingKeys.has(key) ? 'hot' : 'restart';
}

// 设置项的可读名称：优先语言包描述，其次后端描述，最后才回退到 key。
function settingLabel(key) {
  const descKey = `settings.desc.${key}`;
  const translated = t(descKey);
  if (translated !== descKey) return translated;
  return settingDefinitions.get(key)?.description || key;
}

/**
 * @brief 设置项的补充说明：单位、取值含义与默认值
 * @param key 系统设置键
 * @return 说明文本；无说明且无可展示默认值时返回空串
 */
function settingHint(key) {
  const hintKey = `settings.hint.${key}`;
  const hint = t(hintKey);
  const parts = hint === hintKey ? [] : [hint];
  const defaultText = settingDefaultText(key);
  if (defaultText) parts.push(t('settings.defaultValue', { value: defaultText }));
  return parts.join(' · ');
}

/**
 * @brief 以编辑单位展示的默认值
 * @param key 系统设置键
 * @return 数值、开关与下拉项的默认值文本；文本类设置返回空串，避免长 URL 或 JSON 挤占说明
 */
function settingDefaultText(key) {
  const setting = settingDefinitions.get(key);
  const value = settingValueForDisplay(key, setting.default_value ?? '');
  const options = selectSettingOptions.get(key);
  if (options) {
    const option = options.find((item) => item.value === value);
    return option ? t(option.labelKey) : '';
  }
  if (setting.value_type === 'bool') return t(value === 'true' ? 'common.enable' : 'common.disable');
  if (byteSettingKeys.has(key)) return `${value} MiB`;
  return ['int', 'duration', 'float'].includes(setting.value_type) ? value : '';
}

/**
 * @brief 刷新设置行的未保存、非默认与前置开关状态
 * @param key 系统设置键
 * @note 非默认行才显示重置按钮；修改前置开关时同步刷新其从属行
 */
function updateSettingRowState(key) {
  const control = getSettingControl(key);
  if (!control?.row) return;
  const defaultValue = settingValueForDisplay(key, settingDefinitions.get(key)?.default_value ?? '');
  control.row.classList.toggle('setting-row--dirty', isSettingChanged(key, control));
  control.row.classList.toggle('setting-row--custom', control.value !== defaultValue);
  const parents = settingDependencies.get(key);
  if (parents) {
    control.row.classList.toggle('setting-row--inactive', parents.some((parent) => getSettingControl(parent)?.value === 'false'));
  }
  for (const [child, childParents] of settingDependencies) {
    if (childParents.includes(key)) updateSettingRowState(child);
  }
}

/**
 * @brief 超时矩阵的列，对应 settings.timeoutMatrix.<列> 翻译键
 */
const timeoutMatrixColumns = ['firstByte', 'streamIdle', 'stream', 'nonStream'];

/**
 * @brief 承载单个设置状态类（自定义/未保存/未生效）的元素：超时矩阵单元格或设置行
 */
const settingRowSelector = '.setting-matrix-cell, .setting-data-row';

/**
 * @brief 超时矩阵的行：协议范围及其按列排列的设置键
 * @details null 表示该协议没有对应超时项；协议级 0 表示沿用全局值。
 */
const timeoutMatrixRows = [
  ['global', ['upstream_first_byte_timeout', 'stream_idle_timeout', 'stream_timeout', 'non_stream_timeout']],
  ['Anthropic', ['anthropic_first_byte_timeout', 'anthropic_stream_idle_timeout', null, 'anthropic_non_stream_timeout']],
  ['Codex', ['codex_first_byte_timeout', null, null, 'codex_non_stream_timeout']],
  ['OpenAI', ['openai_first_byte_timeout', null, null, 'openai_non_stream_timeout']],
  ['Gemini', ['gemini_first_byte_timeout', null, null, 'gemini_non_stream_timeout']]
];

/**
 * @brief 合并进超时矩阵、不再单独成行的设置键
 */
const timeoutMatrixKeys = new Set(timeoutMatrixRows.flatMap(([, keys]) => keys).filter(Boolean));

/**
 * @brief 设置分组及组内展示顺序；数组顺序即导航顺序
 * @details 分组名取自 settings.group.<id>；未登记的键归入末尾的 other 分组并按键名排序。
 */
const settingGroupKeys = [
  ['routing', ['max_key_retries', 'model_fuzzy_match', 'codex_map_429_to_503']],
  ['timeout', [...timeoutMatrixKeys, 'http_read_timeout_seconds']],
  ['upstream-connection', ['upstream_connection_reuse_limit_seconds', 'ANTIGRAVITY_URL', 'ANTHROPIC_BASE_URL', 'CODEX_BASE_URL', 'XAI_BASE_URL']],
  ['limits', ['max_concurrency', 'max_body_bytes', 'max_image_body_bytes', 'request_body_memory_budget_bytes']],
  ['websocket', ['responses_ws_max_connections', 'responses_ws_max_connections_per_token', 'responses_ws_max_sessions',
    'responses_ws_session_ttl_minutes', 'responses_ws_max_transcript_bytes']],
  ['health', ['enable_health_score', 'health_score_window_minutes', 'health_score_update_interval', 'health_min_confident_sample',
    'success_rate_penalty_weight', 'enable_ttfb_score', 'ttfb_penalty_weight', 'ttfb_max_slow_ratio', 'ttfb_min_confident_sample']],
  ['cooldown', ['cooldown_fallback_enabled', 'cooldown_auth_seconds', 'cooldown_server_seconds', 'cooldown_timeout_seconds',
    'cooldown_rate_limit_seconds', 'cooldown_min_seconds', 'cooldown_max_seconds', globalCooldownRulesSettingKey]],
  ['log', ['log_retention_days', 'debug_log_enabled', 'debug_log_retention_minutes']],
  ['security', ['api_token_login_enabled', 'api_token_show_channels', 'antigravity_sensitive_words']],
  ['ui', ['show_traffic', 'channel_stats_range', 'log_channel_click_action', 'auto_refresh_interval_seconds', 'channel_test_content']],
  ['system', ['auto_update_channel', 'auto_update_interval_hours', 'model_catalog_sync_interval_hours']]
];

/**
 * @brief 当前显示的设置分组；features 为页面常驻的功能模块卡片，搜索时与手机布局下被忽略
 */
let activeSettingsGroup = 'features';

/**
 * @brief 手机布局媒体查询：与样式表断点一致，命中时隐藏分组导航，所有分组纵向连续显示
 */
const settingsMobileLayout = window.matchMedia('(max-width: 768px)');

/**
 * @brief 将表格内设置按分组归类
 * @param settings 后端返回的全部设置
 * @return 非空分组列表，元素为 { id, settings }；弹窗类设置不在其中
 */
function groupSettings(settings) {
  const byKey = new Map(settings.filter((setting) => !isModalSettingKey(setting.key)).map((setting) => [setting.key, setting]));
  const groups = settingGroupKeys.map(([id, keys]) => ({ id, settings: keys.filter((key) => byKey.has(key)).map((key) => byKey.get(key)) }));
  const knownKeys = new Set(settingGroupKeys.flatMap(([, keys]) => keys));
  groups.push({
    id: 'other',
    settings: [...byKey.values()].filter((setting) => !knownKeys.has(setting.key)).sort((a, b) => a.key.localeCompare(b.key))
  });
  return groups.filter((group) => group.settings.length > 0);
}

/**
 * @brief 渲染左侧分组导航，功能模块固定为第一项
 * @param groups groupSettings 返回的表格分组
 */
function renderGroupNav(groups) {
  const nav = document.getElementById('settings-group-nav');
  if (!nav) return;
  nav.innerHTML = '';
  for (const group of [{ id: 'features' }, ...groups]) {
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'settings-nav-item';
    button.dataset.group = group.id;
    button.textContent = t(`settings.group.${group.id}`);
    button.addEventListener('click', () => showSettingsGroup(group.id));
    nav.appendChild(button);
  }
}

/**
 * @brief 切换到指定分组并清空搜索
 * @param groupId 分组标识
 */
function showSettingsGroup(groupId) {
  activeSettingsGroup = groupId;
  const search = document.getElementById('settings-search');
  if (search) search.value = '';
  applySettingsVisibility();
}

/**
 * @brief 按搜索词或当前分组刷新功能卡片、设置行与导航的显示状态
 * @details 有搜索词时跨分组匹配名称、说明与设置键，并只保留有命中的分组标题；
 *          否则手机布局显示全部分组，桌面只显示当前分组。用类而非 hidden 隐藏，因为卡片与设置行的 display 会盖过 [hidden]。
 */
function applySettingsVisibility() {
  const query = (document.getElementById('settings-search')?.value || '').trim().toLowerCase();
  const showAll = settingsMobileLayout.matches;
  const isVisible = (group, text) => (query ? text.toLowerCase().includes(query) : showAll || group === activeSettingsGroup);
  const visibleGroups = new Set();
  for (const card of document.querySelectorAll('#settings-features .settings-feature-card')) {
    const visible = isVisible('features', `${card.dataset.key} ${card.textContent}`);
    card.classList.toggle('is-filtered-out', !visible);
    if (visible) visibleGroups.add('features');
  }
  const rows = Array.from(document.querySelectorAll('#settings-list [data-group]'));
  for (const row of rows) {
    if (row.classList.contains('setting-group-row')) continue;
    const text = `${row.dataset.key || row.dataset.keys} ${(row.querySelector('.setting-col-description') || row).textContent}`;
    const visible = isVisible(row.dataset.group, text);
    row.classList.toggle('is-filtered-out', !visible);
    if (visible) visibleGroups.add(row.dataset.group);
  }
  for (const row of rows) {
    if (row.classList.contains('setting-group-row')) row.classList.toggle('is-filtered-out', !visibleGroups.has(row.dataset.group));
  }
  document.getElementById('settings-features')?.classList.toggle('is-filtered-out', !visibleGroups.has('features'));
  document.getElementById('settings-table-section')?.classList.toggle('is-filtered-out',
    ![...visibleGroups].some((group) => group !== 'features'));
  for (const button of document.querySelectorAll('#settings-group-nav [data-group]')) {
    const active = !query && button.dataset.group === activeSettingsGroup;
    button.classList.toggle('active', active);
    if (active) button.setAttribute('aria-current', 'true');
    else button.removeAttribute('aria-current');
  }
  const empty = document.getElementById('settings-search-empty');
  if (empty) empty.hidden = visibleGroups.size > 0;
}

/**
 * @brief 设置行与超时矩阵单元格共用的重置按钮 HTML
 * @param key 系统设置键
 * @return 按钮 HTML
 */
function settingResetButtonHtml(key) {
  const label = escapeHtml(t('settings.resetToDefault'));
  return `<button type="button" class="btn-icon setting-reset-btn" data-key="${escapeHtml(key)}" data-i18n-title="settings.resetToDefault" data-i18n-aria-label="settings.resetToDefault" title="${label}" aria-label="${label}">
    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M3 12a9 9 0 1 0 9-9 9.75 9.75 0 0 0-6.74 2.74L3 8"/><path d="M3 3v5h5"/></svg>
  </button>`;
}

/**
 * @brief 渲染超时矩阵：行为协议范围，列为超时类型
 * @param settingsByKey 后端返回的设置，按键索引
 * @return 矩阵 HTML；后端未返回或该协议无此项的单元格显示占位符
 * @note 每个输入框以行、列标题作可访问名称，说明与默认值放在 title 中
 */
function renderTimeoutMatrix(settingsByKey) {
  const columnHeaders = timeoutMatrixColumns.map((column) => (
    `<span class="setting-matrix-col" id="timeout-col-${column}" data-i18n="settings.timeoutMatrix.${column}">${escapeHtml(t(`settings.timeoutMatrix.${column}`))}</span>`
  )).join('');
  const rows = timeoutMatrixRows.map(([scope, keys]) => {
    const scopeID = `timeout-row-${scope.toLowerCase()}`;
    const scopeLabel = scope === 'global'
      ? `<span class="setting-matrix-scope" id="${scopeID}" data-i18n="settings.timeoutMatrix.global">${escapeHtml(t('settings.timeoutMatrix.global'))}</span>`
      : `<span class="setting-matrix-scope" id="${scopeID}">${scope}</span>`;
    const cells = keys.map((key, index) => {
      const setting = key && settingsByKey.get(key);
      if (!setting) return '<span class="setting-matrix-cell setting-matrix-cell--empty" aria-hidden="true">—</span>';
      const value = escapeHtml(settingValueForDisplay(key, setting.value));
      return `<span class="setting-matrix-cell"><input type="number" id="${escapeHtml(key)}" value="${value}" class="settings-input settings-input--number"
        aria-labelledby="${scopeID} timeout-col-${timeoutMatrixColumns[index]}" title="${escapeHtml(settingHint(key))}" ${numericInputAttributes(setting)}>${settingResetButtonHtml(key)}</span>`;
    }).join('');
    return scopeLabel + cells;
  }).join('');
  return `<div class="setting-matrix" role="group" aria-labelledby="timeout-matrix-title"><span aria-hidden="true"></span>${columnHeaders}${rows}</div>`;
}

/**
 * @brief 切换语言后刷新 JS 动态写入的分组名、设置标题、说明与摘要
 * @note 带 data-i18n 的静态文本已由 i18n.translatePage 先行更新
 */
function refreshSettingsTranslations() {
  for (const button of document.querySelectorAll('#settings-group-nav [data-group]')) {
    button.textContent = t(`settings.group.${button.dataset.group}`);
  }
  for (const heading of document.querySelectorAll('#settings-list .setting-group-row')) {
    heading.textContent = t(`settings.group.${heading.dataset.group}`);
  }
  for (const setting of settingDefinitions.values()) {
    if (timeoutMatrixKeys.has(setting.key)) {
      const input = document.getElementById(setting.key);
      if (input) input.title = settingHint(setting.key);
      continue;
    }
    const row = document.querySelector(`.setting-data-row[data-key="${setting.key}"]`);
    if (!row) continue;
    row.querySelector('.setting-description-text').textContent = settingLabel(setting.key);
    row.querySelector('.setting-hint').textContent = settingHint(setting.key);
  }
  updateGlobalCooldownRulesSummary(document.getElementById(globalCooldownRulesSettingKey)?.value || '');
  updateMultimodalFallbackSummary(document.getElementById(modelMultimodalFallbackSettingKey)?.value || '');
  updateCustomPricingSummary(document.getElementById(modelCustomPricingSettingKey)?.value || '');
  for (const key of enabledSummaryIDs.keys()) updateEnabledSummary(key, document.getElementById(key)?.value || '');
  renderAdminSessions();
  updateDirtyStatus();
}

/**
 * @brief 两步验证独立于设置草稿，关闭对话框即清除二维码和恢复码。
 */
function bindAdminTOTP() {
  const toggle = document.getElementById('totp-toggle');
  if (!toggle) return;
  const summary = document.getElementById('totp-summary');
  const dialog = document.getElementById('totp-dialog');
  const qr = document.getElementById('totp-qr');
  const code = document.getElementById('totp-code');
  const help = document.getElementById('totp-help');
  const recovery = document.getElementById('totp-recovery');
  const confirm = document.getElementById('totp-confirm');
  const close = document.getElementById('totp-close');
  const error = document.getElementById('totp-error');
  let enabled = null;
  const clear = () => {
    qr.removeAttribute('src');
    qr.hidden = recovery.hidden = true;
    recovery.textContent = error.textContent = code.value = '';
    code.hidden = confirm.hidden = false;
  };
  const render = () => {
    summary.dataset.i18n = enabled === null ? 'common.retry' : enabled ? 'settings.features.enabled' : 'settings.features.disabled';
    summary.textContent = t(summary.dataset.i18n);
    toggle.disabled = false;
  };
  const load = async () => {
    toggle.disabled = true;
    try {
      enabled = (await fetchDataWithAuth('/admin/totp')).enabled;
    } catch (err) {
      enabled = null;
      window.showNotification(err.message, 'error');
    } finally {
      render();
    }
  };
  toggle.onclick = async () => {
    if (enabled === null) return load();
    toggle.disabled = true;
    try {
      clear();
      if (!enabled) {
        const setup = await fetchDataWithAuth('/admin/totp/setup', { method: 'POST' });
        qr.src = setup.qr;
        qr.hidden = false;
      }
      help.textContent = t(enabled ? 'totp.prompt' : 'totp.scan');
      // 卡片只显示状态，由确认按钮说明本次是启用还是停用。
      confirm.dataset.i18n = enabled ? 'common.disable' : 'common.enable';
      confirm.textContent = t(confirm.dataset.i18n);
      confirm.className = `btn ${enabled ? 'btn-danger' : 'btn-primary'}`;
      dialog.showModal();
      code.focus();
    } catch (err) {
      window.showNotification(err.message, 'error');
      await load();
    } finally {
      toggle.disabled = false;
    }
  };
  document.getElementById('totp-form').onsubmit = async (event) => {
    event.preventDefault();
    if (confirm.disabled || confirm.hidden) return;
    confirm.disabled = close.disabled = true;
    error.textContent = '';
    try {
      const data = await fetchDataWithAuth('/admin/totp', {
        method: enabled ? 'DELETE' : 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ code: code.value.trim() })
      });
      enabled = data.enabled;
      render();
      clear();
      if (!enabled) return dialog.close();
      help.textContent = t('totp.save');
      code.hidden = confirm.hidden = true;
      recovery.textContent = data.recoveryCodes.join('\n');
      recovery.hidden = false;
    } catch (err) {
      error.textContent = err.message === 'invalid verification code' ? t('totp.invalid') : err.message;
      code.select();
    } finally {
      confirm.disabled = close.disabled = false;
    }
  };
  close.onclick = () => dialog.close();
  dialog.oncancel = (event) => { if (close.disabled) event.preventDefault(); };
  dialog.onclose = clear;
  window.addEventListener('pagehide', () => { dialog.close(); clear(); });
  load();
}

let adminSessions = null; ///< 最近一次成功加载的会话，null 表示尚未加载
let adminSessionsPreviousFocus = null;

/**
 * @brief 把 User-Agent 概括为“浏览器 · 系统”
 * @param {string} userAgent 会话最近一次登录或续期的 User-Agent
 * @returns {string} 无法识别浏览器时返回产品标识（如 curl/8.7.1），为空时返回“未知”
 */
function describeUserAgent(userAgent) {
  if (!userAgent) return t('settings.sessions.unknown');
  // Edge、Opera 的 UA 含 Chrome，Chrome 的 UA 含 Safari，须按此顺序匹配。
  const match = (rules) => rules.find(([, pattern]) => pattern.test(userAgent))?.[0];
  const browser = match([
    ['Edge', /Edg(e|A|iOS)?\//], ['Opera', /OPR\//], ['Firefox', /(Firefox|FxiOS)\//],
    ['Chrome', /(Chrome|CriOS)\//], ['Safari', /Safari\//]
  ]) || userAgent.split(' ')[0];
  const system = match([
    ['iOS', /iPhone|iPad/], ['Android', /Android/], ['Windows', /Windows/],
    ['macOS', /Mac OS X/], ['ChromeOS', /CrOS/], ['Linux', /Linux/]
  ]);
  return system ? `${browser} · ${system}` : browser;
}

/**
 * @brief 按已加载的会话刷新功能卡片计数和弹窗列表，当前会话置顶
 */
function renderAdminSessions() {
  const rows = document.getElementById('adminSessionsRows');
  if (!rows || !adminSessions) return;
  document.getElementById('admin-sessions-summary').textContent = t('settings.sessions.count', { count: adminSessions.length });
  const cell = (key, html) => `<td data-mobile-label="${escapeHtml(t(key))}">${html}</td>`;
  const time = (key, seconds) => cell(key, escapeHtml(formatRuntimeTimestamp(seconds * 1000)));
  rows.innerHTML = [...adminSessions].sort((a, b) => b.current - a.current).map((session) => {
    const browser = `<span title="${escapeHtml(session.user_agent)}">${escapeHtml(describeUserAgent(session.user_agent))}</span>`;
    const action = session.current
      ? `<span class="settings-dialog-count">${escapeHtml(t('settings.sessions.current'))}</span>`
      : `<button type="button" class="btn btn-danger-soft btn-sm" data-action="revoke-admin-session" data-session-id="${escapeHtml(session.id)}">${escapeHtml(t('settings.sessions.revokeOne'))}</button>`;
    return `<tr class="mobile-card-row">${cell('settings.sessions.browser', browser)}${
      cell('settings.sessions.ip', escapeHtml(session.client_ip || t('settings.sessions.unknown')))}${
      time('settings.sessions.loginAt', session.login_at)}${
      time('settings.sessions.renewedAt', session.renewed_at)}${
      time('settings.sessions.expiresAt', session.expires_at)}${
      cell('common.actions', action)}</tr>`;
  }).join('');
}

/**
 * @brief 重新加载会话；失败时保留已有列表，并在弹窗和未加载过的卡片上显示错误
 */
async function loadAdminSessions() {
  const error = document.getElementById('adminSessionsError');
  try {
    adminSessions = await fetchDataWithAuth('/admin/sessions');
    error.hidden = true;
    renderAdminSessions();
  } catch (err) {
    error.textContent = err.message;
    error.hidden = false;
    if (!adminSessions) document.getElementById('admin-sessions-summary').textContent = err.message;
  }
}

function closeAdminSessionsModal() {
  const modal = document.getElementById('adminSessionsModal');
  modal.classList.remove('show');
  modal.setAttribute('aria-hidden', 'true');
  document.querySelector('.app-container')?.removeAttribute('inert');
  adminSessionsPreviousFocus?.focus();
  adminSessionsPreviousFocus = null;
}

/**
 * @brief 绑定管理员会话卡片与弹窗；吊销操作独立于设置草稿，确认后立即生效
 */
function bindAdminSessions() {
  const trigger = document.getElementById('admin-sessions-btn');
  if (!trigger) return;
  const modal = document.getElementById('adminSessionsModal');
  trigger.addEventListener('click', () => {
    adminSessionsPreviousFocus = trigger;
    document.querySelector('.app-container')?.setAttribute('inert', '');
    modal.classList.add('show');
    modal.setAttribute('aria-hidden', 'false');
    modal.querySelector('.close-btn').focus();
    loadAdminSessions();
  });
  modal.addEventListener('keydown', (event) => {
    if (event.key === 'Tab') trapModalFocus(modal, event);
  });
  modal.addEventListener('click', async (event) => {
    const button = event.target.closest('[data-action]');
    if (event.target === modal || button?.dataset.action === 'close-admin-sessions') return closeAdminSessionsModal();
    if (button?.dataset.action !== 'revoke-admin-session') return;
    if (!await window.showConfirm({ message: t('settings.sessions.confirmOne'), danger: true })) return;
    button.disabled = true;
    try {
      await fetchDataWithAuth(`/admin/sessions/${encodeURIComponent(button.dataset.sessionId)}`, { method: 'DELETE' });
      await loadAdminSessions();
      modal.querySelector('.close-btn').focus();
    } catch (err) {
      window.showNotification(err.message, 'error');
    } finally {
      button.disabled = false;
    }
  });
  document.getElementById('revoke-sessions').addEventListener('click', async () => {
    if (!await window.showConfirm({ message: t('settings.sessions.confirm'), danger: true })) return;
    try {
      await fetchDataWithAuth('/admin/sessions', { method: 'DELETE' });
      window.WebAuth.clearWebSession(localStorage);
      window.location.replace('/web/login.html');
    } catch (err) {
      window.showNotification(err.message, 'error');
    }
  });
  loadAdminSessions();
}

/**
 * @brief 独立管理自动化密钥；不进入设置草稿，关闭弹窗或离开页面后清除明文。
 */
function bindAdminAPIKey() {
  const rotate = document.getElementById('admin-key-rotate');
  if (!rotate) return;
  const revoke = document.getElementById('admin-key-revoke');
  const dialog = document.getElementById('admin-key-dialog');
  const summary = document.getElementById('admin-key-summary');
  const status = document.getElementById('admin-key-status');
  const feedback = document.getElementById('admin-key-feedback');
  const result = document.getElementById('admin-key-result');
  const value = document.getElementById('admin-key-value');
  let enabled = null;
  const clear = () => {
    value.value = '';
    feedback.textContent = '';
    result.hidden = true;
  };
  const update = async (method) => {
    rotate.disabled = revoke.disabled = true;
    try {
      if (method !== 'GET' && enabled && !await window.showConfirm({
        title: 'Admin API Key', message: t('settings.adminKey.confirm'),
        confirmText: method === 'POST' ? rotate.textContent : revoke.textContent
      })) return;
      clear();
      const data = await fetchDataWithAuth('/admin/api-key', { method });
      enabled = data.enabled;
      const details = [t(enabled ? 'common.enabled' : 'common.disabled')];
      if (enabled && data.mask) details.push(data.mask);
      if (enabled && data.generated_at > 0) {
        details.push(t('settings.adminKey.generatedAt', { time: formatRuntimeTimestamp(data.generated_at * 1000) }));
      }
      summary.textContent = details[0];
      status.textContent = details.join(' · ');
      rotate.textContent = t(enabled ? 'settings.adminKey.rotate' : 'settings.adminKey.generate');
      revoke.hidden = !enabled;
      if (data.key) {
        value.value = data.key;
        result.hidden = false;
        value.select();
      }
    } catch (err) {
      enabled = null;
      summary.textContent = status.textContent = err.message;
      rotate.textContent = t('common.retry');
      revoke.hidden = true;
    } finally {
      rotate.disabled = revoke.disabled = false;
    }
  };
  rotate.onclick = () => update(enabled === null ? 'GET' : 'POST');
  revoke.onclick = () => update('DELETE');
  document.getElementById('admin-key-btn').onclick = () => dialog.showModal();
  document.getElementById('admin-key-dismiss').onclick = () => dialog.close();
  dialog.onclose = clear;
  document.getElementById('admin-key-copy').onclick = async () => {
    try {
      await window.copyToClipboard(value.value);
      feedback.textContent = t('tokens.msg.copySuccess');
    } catch {
      value.select();
      feedback.textContent = t('settings.adminKey.manual');
    }
  };
  window.addEventListener('pagehide', clear);
  update('GET');
}

async function loadSettings() {
  const list = document.getElementById('settings-list');
  try {
    const data = await fetchDataWithAuth('/admin/settings');
    if (!Array.isArray(data)) throw new Error(t('settings.msg.invalidResponse'));
    renderSettings(data);
  } catch (err) {
    console.error('Failed to load settings:', err);
    if (list) renderSettingsLoadError(list, err);
    else showError(t('settings.msg.loadFailed') + ': ' + err.message);
  }
}

/**
 * @brief 加载失败时在设置列表内给出原因与重试入口
 * @param list 设置列表容器
 * @param err 加载错误
 * @note 重试经列表的事件委托重新调用 loadSettings
 */
function renderSettingsLoadError(list, err) {
  initSettingsEventDelegation();
  list.innerHTML = `
    <div class="settings-load-error" role="alert">
      <span>${escapeHtml(t('settings.msg.loadFailed') + ': ' + (err?.message || ''))}</span>
      <button type="button" class="btn btn-secondary" data-action="retry-load-settings">${escapeHtml(t('common.retry'))}</button>
    </div>`;
}

/**
 * @brief 渲染全部设置：弹窗类写入隐藏输入，其余按分组渲染为设置行，超时项合并为矩阵
 * @param settings 后端 /admin/settings 返回的设置列表
 * @note 重置原始值基线；重新加载时保留当前分组
 */
function renderSettings(settings) {
  const list = document.getElementById('settings-list');
  originalSettings = {};
  settingDefinitions = new Map(settings.map((setting) => [setting.key, setting]));
  list.innerHTML = '';

  // 初始化事件委托（仅一次）
  initSettingsEventDelegation();

  for (const s of settings) {
    const displayValue = settingValueForDisplay(s.key, s.value);
    originalSettings[s.key] = displayValue;
    if (!isModalSettingKey(s.key)) continue;
    const target = document.getElementById(s.key);
    if (target) target.value = displayValue;
    if (s.key === modelMultimodalFallbackSettingKey) updateMultimodalFallbackSummary(displayValue);
    else if (s.key === modelCustomPricingSettingKey) updateCustomPricingSummary(displayValue);
    else updateEnabledSummary(s.key, displayValue);
  }

  const groups = groupSettings(settings);
  renderGroupNav(groups);

  for (const g of groups) {
    const groupRow = TemplateEngine.render('tpl-setting-group-row', {
      groupId: g.id,
      groupName: t(`settings.group.${g.id}`)
    });
    if (groupRow) list.appendChild(groupRow);

    const matrixKeys = g.settings.filter((s) => timeoutMatrixKeys.has(s.key)).map((s) => s.key);
    if (matrixKeys.length > 0) {
      const matrixRow = TemplateEngine.render('tpl-setting-matrix-row', {
        groupId: g.id,
        keys: matrixKeys.join(' '),
        title: t('settings.timeoutMatrix.title'),
        hint: t('settings.timeoutMatrix.hint'),
        matrixHtml: renderTimeoutMatrix(settingDefinitions)
      });
      if (matrixRow) list.appendChild(matrixRow);
    }

    for (const s of g.settings) {
      if (timeoutMatrixKeys.has(s.key)) continue;
      const displayValue = settingValueForDisplay(s.key, s.value);
      const row = TemplateEngine.render('tpl-setting-row', {
        key: s.key,
        groupId: g.id,
        description: settingLabel(s.key),
        hint: settingHint(s.key),
        inputHtml: renderInput({ ...s, value: displayValue }),
        resetHtml: settingResetButtonHtml(s.key)
      });
      if (row) list.appendChild(row);
    }
  }
  for (const g of groups) {
    for (const s of g.settings) updateSettingRowState(s.key);
  }
  applySettingsVisibility();
  updateDirtyStatus();
}

// 初始化事件委托（替代 inline onclick）
function initSettingsEventDelegation() {
  const list = document.getElementById('settings-list');
  if (!list || list.dataset.delegated) return;
  list.dataset.delegated = 'true';

  // 重置按钮点击
  list.addEventListener('click', (e) => {
    const retryBtn = e.target.closest('[data-action="retry-load-settings"]');
    if (retryBtn) {
      retryBtn.disabled = true;
      loadSettings();
      return;
    }
    const editGlobalRulesBtn = e.target.closest('[data-action="edit-global-cooldown-rules"]');
    if (editGlobalRulesBtn) {
      openGlobalCooldownRulesModal(editGlobalRulesBtn);
      return;
    }
    const updateCheckBtn = e.target.closest('[data-action="check-for-updates"]');
    if (updateCheckBtn) {
      checkForUpdates(updateCheckBtn);
      return;
    }
    const resetBtn = e.target.closest('.setting-reset-btn');
    if (resetBtn) {
      resetSetting(resetBtn.dataset.key);
    }
  });

  // 输入变更：input 让脏状态与错误标记随键入即时更新，change 覆盖 radio/select
  const onEdit = (e) => {
    const input = e.target.closest('input, select');
    if (input) markChanged(input);
  };
  list.addEventListener('input', onEdit);
  list.addEventListener('change', onEdit);
}

// 手动触发完整更新流程：检查、下载、校验、替换，之后由服务端等待空闲重启。
async function checkForUpdates(button) {
  if (button.disabled) return;
  button.disabled = true;
  button.setAttribute?.('aria-busy', 'true');
  try {
    const result = await fetchDataWithAuth('/admin/update/check', { method: 'POST' });
    if (result.pending_restart) {
      showSuccess(t('settings.updateCheck.pendingRestart', { version: result.pending_version }));
    } else if (result.has_update) {
      showSuccess(t('settings.updateCheck.found', { version: result.latest_version }));
    } else {
      showSuccess(t('settings.updateCheck.upToDate', { version: result.latest_version }));
    }
  } catch (err) {
    showError(t('settings.updateCheck.failed') + ': ' + err.message);
  } finally {
    button.disabled = false;
    button.removeAttribute?.('aria-busy');
  }
}

function renderInput(setting) {
  const safeKey = escapeHtml(setting.key);
  const safeValue = escapeHtml(setting.value);
  const placeholder = oauthBaseURLPlaceholders.get(setting.key);
  const placeholderAttribute = placeholder ? `placeholder="${escapeHtml(placeholder)}"` : '';
  const textWidthClass = setting.key === 'antigravity_sensitive_words' ? ' settings-input--double'
    : setting.key === 'channel_test_content' || oauthBaseURLPlaceholders.has(setting.key) ? ' settings-input--wide' : '';
  const numericAttributes = numericInputAttributes(setting);

  if (setting.key === globalCooldownRulesSettingKey) {
    const count = globalCooldownRuleCount(setting.value);
    return `
      <div class="global-cooldown-rules-control">
        <input type="hidden" id="${safeKey}" value="${safeValue}">
        <button type="button" class="btn btn-secondary" data-action="edit-global-cooldown-rules" data-i18n="settings.globalCooldownRules.edit">
          ${escapeHtml(t('settings.globalCooldownRules.edit'))}
        </button>
        <span id="global-cooldown-rules-summary" class="global-cooldown-rules-summary">
          ${escapeHtml(t('settings.globalCooldownRules.ruleCount', { count }))}
        </span>
      </div>`;
  }

  const selectOptions = selectSettingOptions.get(setting.key);
  if (selectOptions) {
    const optionsHtml = selectOptions.map(({ value, labelKey }) => (
      `<option value="${value}" data-i18n="${labelKey}" ${setting.value === value ? 'selected' : ''}>${escapeHtml(t(labelKey))}</option>`
    )).join('');
    const selectHtml = `
      <select id="${safeKey}" class="settings-input settings-input--select">
        ${optionsHtml}
      </select>`;
    // 更新渠道旁提供手动检测按钮（容器版后端不返回该配置项）。
    if (setting.key === 'auto_update_channel') {
      return `
        <div class="settings-update-channel-control">
          ${selectHtml}
          <button type="button" class="btn btn-secondary settings-update-check-btn" data-action="check-for-updates" data-i18n="settings.updateCheck.check">
            ${escapeHtml(t('settings.updateCheck.check'))}
          </button>
        </div>`;
    }
    return selectHtml;
  }

  if (byteSettingKeys.has(setting.key)) {
    return `<input type="number" id="${safeKey}" value="${safeValue}" class="settings-input settings-input--number" ${numericAttributes}>`;
  }

  switch (setting.value_type) {
    case 'bool':
      const isTrue = setting.value === 'true' || setting.value === '1';
      return `
        <div class="settings-bool-group">
          <label class="settings-bool-option">
            <input type="radio" name="${safeKey}" value="true" ${isTrue ? 'checked' : ''}> <span data-i18n="common.enable">${t('common.enable')}</span>
          </label>
          <label class="settings-bool-option">
            <input type="radio" name="${safeKey}" value="false" ${!isTrue ? 'checked' : ''}> <span data-i18n="common.disable">${t('common.disable')}</span>
          </label>
        </div>`;
    case 'int':
    case 'duration':
      return `<input type="number" id="${safeKey}" value="${safeValue}" class="settings-input settings-input--number" ${numericAttributes}>`;
    case 'float':
      return `<input type="number" id="${safeKey}" value="${safeValue}" class="settings-input settings-input--number" ${numericAttributes}>`;
    default:
      return `<input type="text" id="${safeKey}" value="${safeValue}" ${placeholderAttribute} class="settings-input settings-input--text${textWidthClass}">`;
  }
}

/**
 * @brief 控件编辑后刷新错误标记、行状态与未保存计数
 * @param input 触发编辑的输入控件
 */
function markChanged(input) {
  const row = input.closest(settingRowSelector);
  if (!row) return; // 功能模块的 hidden input 没有设置行可高亮
  const key = input.type === 'radio' ? input.name : input.id;
  setSettingInvalid(key, false);
  updateSettingRowState(key);
  updateDirtyStatus();
}

// 弹窗设置的值存放在 hidden input，错误标记与聚焦需落到可见的编辑器控件上。
function modalSettingEditorControls(key) {
  const editorID = key === 'reasoning_auto' ? 'reasoningAutoEditor' : key === 'privacy_redaction' ? 'privacyRedactionEditor' : '';
  const editor = editorID ? document.getElementById(editorID) : null;
  return editor ? Array.from(editor.querySelectorAll('input, select, textarea')) : [];
}

function setSettingInvalid(key, invalid) {
  const control = getSettingControl(key);
  if (!control) return;
  const editorControls = modalSettingEditorControls(key);
  const inputs = control.radios ? Array.from(control.radios) : [control.input, ...editorControls.filter(item => item !== control.input)];
  for (const input of inputs) {
    if (invalid) input.setAttribute?.('aria-invalid', 'true');
    else input.removeAttribute?.('aria-invalid');
    input.classList?.toggle('is-invalid', invalid);
  }
}

/**
 * @brief 定位到设置控件：切换到其所在分组并滚动聚焦，弹窗类设置打开对应弹窗
 * @param key 系统设置键
 * @note 会清空搜索词
 */
function focusSettingControl(key) {
  const control = getSettingControl(key);
  if (!control?.input) return;
  const groupId = control.input.closest('[data-group]')?.dataset.group;
  if (groupId) showSettingsGroup(groupId);
  control.row?.scrollIntoView?.({ behavior: 'smooth', block: 'center' });
  if (key === 'reasoning_auto') openReasoningAutoModal(document.getElementById('reasoning-auto-btn'));
  if (key === 'privacy_redaction') openPrivacyRedactionModal(document.getElementById('privacy-redaction-btn'));
  const target = modalSettingEditorControls(key).find(item => item.type !== 'hidden' && !item.disabled);
  (target || control.input).focus?.({ preventScroll: true });
}

function isSettingChanged(key, control) {
  return control.value !== originalSettings[key];
}

function changedSettingKeys() {
  return Object.keys(originalSettings).filter((key) => {
    const control = getSettingControl(key);
    return control ? isSettingChanged(key, control) : false;
  });
}

function hasUnsavedSettings() {
  return changedSettingKeys().length > 0;
}

/**
 * @brief 刷新保存栏的未保存计数与导航上的分组修改标记
 */
function updateDirtyStatus() {
  const changedKeys = changedSettingKeys();
  const changedGroups = new Set(changedKeys.map((key) => getSettingControl(key).input.closest('[data-group]')?.dataset.group));
  for (const button of document.querySelectorAll('#settings-group-nav [data-group]')) {
    button.classList.toggle('has-changes', changedGroups.has(button.dataset.group));
  }
  const status = document.getElementById('settings-dirty-status');
  if (!status) return;
  const count = changedKeys.length;
  status.textContent = count > 0
    ? t('settings.savebar.dirty', { count })
    : t('settings.savebar.clean');
  status.dataset.dirty = count > 0 ? 'true' : 'false';
}

/**
 * @brief 获取设置对应的控件、状态承载元素与当前值
 * @param key 系统设置键
 * @return { input, radios?, row, value }；row 为超时矩阵单元格或设置行，功能模块的 hidden input 为 null；
 *         页面无此控件时返回 null
 */
function getSettingControl(key) {
  const input = document.getElementById(key);
  if (input) {
    return {
      input,
      row: input.closest(settingRowSelector),
      value: input.value
    };
  }

  const radios = document.querySelectorAll(`input[name="${key}"]`);
  if (radios.length === 0) return null;

  const checkedRadio = document.querySelector(`input[name="${key}"]:checked`);
  return {
    input: radios[0],
    radios,
    row: radios[0].closest(settingRowSelector),
    value: checkedRadio ? checkedRadio.value : ''
  };
}

/**
 * @brief 将存储值写回控件并刷新相关摘要
 * @param key 系统设置键
 * @param value 存储格式的值
 * @return 设置控件；页面无此控件时返回 null
 * @note 不更新原始值基线与行状态
 */
function setSettingControlValue(key, value) {
  const normalizedValue = settingValueForDisplay(key, value);
  const control = getSettingControl(key);

  if (control?.radios) {
    for (const radio of control.radios) {
      radio.checked = radio.value === normalizedValue
        || (normalizedValue === '1' && radio.value === 'true')
        || (normalizedValue === '0' && radio.value === 'false');
    }
  } else if (control?.input) {
    control.input.value = normalizedValue;
  }

  if (key === globalCooldownRulesSettingKey) updateGlobalCooldownRulesSummary(normalizedValue);
  if (key === modelMultimodalFallbackSettingKey) updateMultimodalFallbackSummary(normalizedValue);
  if (key === modelCustomPricingSettingKey) updateCustomPricingSummary(normalizedValue);
  updateEnabledSummary(key, normalizedValue);
  return control;
}

/**
 * @brief 保存成功后同步控件值与原始值基线
 * @param key 系统设置键
 * @param value 已保存的存储格式值
 */
function syncSettingState(key, value) {
  const normalizedValue = settingValueForDisplay(key, value);
  const control = setSettingControlValue(key, value);

  originalSettings[key] = normalizedValue;
  if (control?.row) updateSettingRowState(key);
  updateDirtyStatus();
}

// 校验全部已改动设置，返回 { updates, invalid }；invalid 按页面顺序列出每个错误项。
function collectSettingUpdates() {
  const updates = {};
  const invalid = [];

  for (const key of changedSettingKeys()) {
    const control = getSettingControl(key);
    const setting = settingDefinitions.get(key);
    const validationError = setting ? validateSettingInput(setting, control.value) : '';
    if (validationError) {
      invalid.push({ key, reason: validationError });
      continue;
    }
    updates[key] = settingValueForStorage(key, control.value);
  }

  if (('cooldown_min_seconds' in updates || 'cooldown_max_seconds' in updates)
    && !invalid.some(({ key }) => key === 'cooldown_min_seconds' || key === 'cooldown_max_seconds')) {
    const minSeconds = Number(getSettingControl('cooldown_min_seconds')?.value);
    const maxSeconds = Number(getSettingControl('cooldown_max_seconds')?.value);
    if (minSeconds > maxSeconds) {
      const reason = t('settings.msg.invalidCooldownBounds', {
        min: settingLabel('cooldown_min_seconds'),
        max: settingLabel('cooldown_max_seconds')
      });
      invalid.push({ key: 'cooldown_min_seconds', reason }, { key: 'cooldown_max_seconds', reason });
    }
  }
  return { updates, invalid };
}

function reportInvalidSettings(invalid) {
  for (const { key } of invalid) setSettingInvalid(key, true);
  const details = invalid.map(({ key, reason }) => t('settings.msg.invalidValue', { name: settingLabel(key), reason }));
  showError(details.length === 1
    ? details[0]
    : t('settings.msg.invalidValues', { count: details.length, details: details.join(t('settings.msg.detailSeparator')) }));
  focusSettingControl(invalid[0].key);
}

async function saveAllSettings() {
  for (const key of Object.keys(originalSettings)) setSettingInvalid(key, false);
  const { updates, invalid } = collectSettingUpdates();
  if (invalid.length > 0) {
    reportInvalidSettings(invalid);
    return;
  }

  const savedKeys = Object.keys(updates);
  if (savedKeys.length === 0) {
    window.showNotification(t('settings.msg.noChanges'), 'info');
    return;
  }

  const restartLabels = savedKeys.filter((key) => settingEffectMode(key) === 'restart').map(settingLabel);
  const confirmed = await window.showConfirm({
    title: t('settings.saveAll'),
    message: t(restartLabels.length > 0 ? 'settings.msg.confirmSave' : 'settings.msg.confirmSaveHot'),
    confirmText: t('settings.saveAll')
  });
  if (!confirmed) return;

  // 使用批量更新接口（单次请求，事务保护）
  try {
    await fetchDataWithAuth('/admin/settings/batch', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(updates)
    });

    for (const [key, value] of Object.entries(updates)) {
      syncSettingState(key, value);
    }

    showSuccess(restartLabels.length > 0
      ? t('settings.msg.savedRestart', { count: savedKeys.length, names: restartLabels.join(t('settings.msg.listSeparator')) })
      : t('settings.msg.savedHot', { count: savedKeys.length }));
  } catch (err) {
    console.error('保存异常:', err);
    showError(t('settings.msg.saveFailed') + ': ' + err.message);
  }
}

function resetSetting(key) {
  const setting = settingDefinitions.get(key);
  if (!setting) {
    showError(t('settings.msg.resetUnavailable', { key }));
    return;
  }

  const control = setSettingControlValue(key, setting.default_value ?? '');
  if (control?.input) markChanged(control.input);
}

window.i18n?.onLocaleChange?.(refreshSettingsTranslations);

window.initPageBootstrap({
  topbarKey: 'settings',
  run: () => {
    bindSettingsPageActions();
    bindAdminAPIKey();
    bindAdminTOTP();
    bindAdminSessions();
    window.guardUnsavedChanges?.(hasUnsavedSettings);
    loadSettings();
  }
});
