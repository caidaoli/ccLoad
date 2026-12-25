let channelsLoadSequence = 0;

function buildChannelsListParams() {
  const params = new URLSearchParams();
  if (filters.search) {
    params.set(filters.searchExact ? 'channel_name' : 'search', filters.search);
  }
  if (filters.status && filters.status !== 'all') {
    params.set('status', filters.status);
  }
  if (filters.authType && filters.authType !== 'all') {
    params.set('auth_type', filters.authType);
  }
  if (filters.model && filters.model !== 'all') {
    params.set(filters.modelExact ? 'model' : 'model_like', filters.model);
  }
  params.set('sort', channelsSort.key);
  params.set('order', channelsSort.order);
  params.set('limit', String(channelsPageSize));
  params.set('offset', String((channelsCurrentPage - 1) * channelsPageSize));
  return params;
}

/**
 * @brief 按行对象共享弹层和渠道测试的名称请求；列表刷新后自动失效。
 */
const channelModelNameRequests = new WeakMap();

/**
 * @brief 补齐大渠道的请求名，不加载重定向、定价或 Key。
 * @param channel 带模型摘要的管理端列表行。
 * @return 完整请求名数组的 Promise；失败时清除缓存并向调用方抛错。
 */
function loadChannelModelNames(channel) {
  if (!channelModelNameRequests.has(channel)) {
    const request = fetchDataWithAuth(`/admin/channels/${channel.id}?models=names`).then(names => {
      if (!Array.isArray(names)) throw new Error('Invalid channel model names');
      return names;
    }).catch(error => {
      channelModelNameRequests.delete(channel);
      throw error;
    });
    channelModelNameRequests.set(channel, request);
  }
  return channelModelNameRequests.get(channel);
}

/**
 * @brief 拉取当前页；仅管理列表请求模型摘要，令牌视图沿用独立权限契约。
 * @param options 刷新额度和错误传播选项。
 * @return 列表刷新完成的 Promise，过期请求不更新页面。
 */
async function loadChannels(options = {}) {
  const loadSequence = ++channelsLoadSequence;
  const usageStates = typeof snapshotOAuthUsageStates === 'function' ? snapshotOAuthUsageStates() : null;
  try {
    const params = buildChannelsListParams();
    const listBase = channelsReadURL('/admin/channels', '/dashboard/channels');
    if (listBase === '/admin/channels') params.set('models', 'preview');
    params.set('range', channelStatsRange);
    const url = listBase + '?' + params.toString();
    const resp = await fetchAPIWithAuth(url);
    if (loadSequence !== channelsLoadSequence) return;
    if (!resp.success) {
      throw new Error(resp.error || window.t('channels.loadChannelsFailed'));
    }

    channels = Array.isArray(resp.data) ? resp.data : [];
    channelsLoadFailed = false;
    if (typeof syncAnthropicResetCreditsFromChannels === 'function') {
      syncAnthropicResetCreditsFromChannels(channels);
    }
    if (typeof syncOAuthUsageFromChannels === 'function') {
      syncOAuthUsageFromChannels(channels, usageStates);
    }
    channelsTotalCount = Number.isFinite(resp.count) ? resp.count : channels.length;
    channelsTotalPages = Math.max(1, Math.ceil(channelsTotalCount / channelsPageSize));

    if (channelsCurrentPage > channelsTotalPages) {
      channelsCurrentPage = channelsTotalPages;
      return loadChannels(options);
    }

    if (typeof syncSelectedChannelsWithLoadedChannels === 'function') {
      syncSelectedChannelsWithLoadedChannels();
    }

    filterChannels();
    if (typeof updateChannelsPagination === 'function') {
      updateChannelsPagination();
    }
    if (options.refreshUsage !== false && typeof maybeAutoRefreshActiveChannelUsage === 'function') {
      void maybeAutoRefreshActiveChannelUsage(channels.map(channel => channel.id));
    }
  } catch (e) {
    if (loadSequence !== channelsLoadSequence) return;
    console.error('Failed to load channels', e);
    channelsLoadFailed = true;
    if (options.throwOnError) throw e;
    // 已有列表时保留旧数据仅提示；空列表由 renderChannels 渲染就地错误与重试按钮
    if (channels.length === 0) renderChannels();
    else window.showError(window.t('channels.loadChannelsFailed'));
  }
}

// CRUD 操作后同时刷新列表分页与筛选下拉全集
async function reloadChannelsList(options = {}) {
  await Promise.all([
    loadChannelsFilterOptions(options),
    loadChannels(options)
  ]);
}

// 加载渠道筛选下拉全集，与列表的分页和全部筛选条件彻底解耦
async function loadChannelsFilterOptions(options = {}) {
  try {
    const params = new URLSearchParams();
    const optionsBase = channelsReadURL('/admin/channels/filter-options', '/dashboard/channels/filter-options');
    params.set('range', channelStatsRange);
    const url = optionsBase + '?' + params.toString();
    const data = await fetchDataWithAuth(url);
    allAvailableChannelNames = Array.isArray(data && data.channel_names) ? data.channel_names : [];
    allAvailableModels = Array.isArray(data && data.models) ? data.models : [];
  } catch (e) {
    console.error('Failed to load filter options', e);
    if (options.throwOnError) throw e;
    allAvailableChannelNames = [];
    allAvailableModels = [];
  }
  if (typeof updateModelOptions === 'function') updateModelOptions();
  if (typeof updateChannelNameOptions === 'function') updateChannelNameOptions();
}

async function loadChannelStatsRange() {
  try {
    const setting = await fetchDataWithAuth('/admin/settings/channel_stats_range');
    if (setting && setting.value) {
      channelStatsRange = setting.value;
    }
  } catch (e) {
    console.error('Failed to load stats range setting', e);
  }
}

async function loadChannelStats(range = channelStatsRange) {
  try {
    const params = new URLSearchParams({ range, limit: '500', offset: '0' });
    const data = await fetchDataWithAuth(`/dashboard/stats?${params.toString()}`);
    channelStatsById = aggregateChannelStats((data && data.stats) || []);
    filterChannels();
  } catch (err) {
    console.error('Failed to load channel stats', err);
  }
}

function aggregateChannelStats(statsEntries = []) {
  const result = {};

  for (const entry of statsEntries) {
    const channelId = Number(entry.channel_id || entry.channelID);
    if (!Number.isFinite(channelId) || channelId <= 0) continue;

    if (!result[channelId]) {
      result[channelId] = {
        success: 0,
        error: 0,
        total: 0,
        totalInputTokens: 0,
        totalOutputTokens: 0,
        speedOutputTokens: 0,
        speedDurationSeconds: 0,
        totalCacheReadInputTokens: 0,
        totalCacheCreationInputTokens: 0,
        totalCost: 0,
        effectiveCost: 0,
        lastSuccessAt: 0,
        lastSuccessID: 0,
        lastRequestAt: 0,
        lastRequestID: 0,
        lastRequestStatus: null,
        lastRequestMessage: '',
        _firstByteWeightedSum: 0,
        _firstByteWeight: 0,
        _durationWeightedSum: 0,
        _durationWeight: 0
      };
    }

    const stats = result[channelId];
    const success = toSafeNumber(entry.success);
    const error = toSafeNumber(entry.error);
    const total = toSafeNumber(entry.total);

    stats.success += success;
    stats.error += error;
    stats.total += total;

    // 首字/耗时均值按各自样本数加权：首字只来自成功流式请求，按成功数加权会被非流式模型稀释
    const avgFirstByte = Number(entry.avg_first_byte_time_seconds);
    const firstByteCount = toSafeNumber(entry.first_byte_count);
    if (Number.isFinite(avgFirstByte) && avgFirstByte > 0 && firstByteCount > 0) {
      stats._firstByteWeightedSum += avgFirstByte * firstByteCount;
      stats._firstByteWeight += firstByteCount;
    }

    const avgDuration = Number(entry.avg_duration_seconds);
    const durationCount = toSafeNumber(entry.duration_count);
    if (Number.isFinite(avgDuration) && avgDuration > 0 && durationCount > 0) {
      stats._durationWeightedSum += avgDuration * durationCount;
      stats._durationWeight += durationCount;
    }

    stats.totalInputTokens += toSafeNumber(entry.total_input_tokens);
    stats.totalOutputTokens += toSafeNumber(entry.total_output_tokens);
    stats.speedOutputTokens += toSafeNumber(entry.speed_output_tokens);
    stats.speedDurationSeconds += toSafeNumber(entry.speed_duration_seconds);
    stats.totalCacheReadInputTokens += toSafeNumber(entry.total_cache_read_input_tokens);
    stats.totalCacheCreationInputTokens += toSafeNumber(entry.total_cache_creation_input_tokens);
    stats.totalCost += toSafeNumber(entry.total_cost);
    stats.effectiveCost += (entry.effective_cost !== undefined && entry.effective_cost !== null)
      ? toSafeNumber(entry.effective_cost)
      : toSafeNumber(entry.total_cost);

    const lastSuccessAt = toTimestampMs(entry.last_success_at ?? entry.lastSuccessAt);
    const lastSuccessID = toPositiveNumber(entry.last_success_id ?? entry.lastSuccessId);
    if (lastSuccessAt > stats.lastSuccessAt
      || (lastSuccessAt > 0 && lastSuccessAt === stats.lastSuccessAt && lastSuccessID > stats.lastSuccessID)) {
      stats.lastSuccessAt = lastSuccessAt;
      stats.lastSuccessID = lastSuccessID;
    }

    const lastRequestAt = toTimestampMs(entry.last_request_at ?? entry.lastRequestAt);
    const lastRequestID = toPositiveNumber(entry.last_request_id ?? entry.lastRequestId);
    if (lastRequestAt > stats.lastRequestAt
      || (lastRequestAt > 0 && lastRequestAt === stats.lastRequestAt && lastRequestID > stats.lastRequestID)) {
      stats.lastRequestAt = lastRequestAt;
      stats.lastRequestID = lastRequestID;
      stats.lastRequestStatus = Number.isFinite(Number(entry.last_request_status ?? entry.lastRequestStatus))
        ? Number(entry.last_request_status ?? entry.lastRequestStatus)
        : null;
      stats.lastRequestMessage = entry.last_request_message || entry.lastRequestMessage || '';
    }
  }

  for (const id of Object.keys(result)) {
    const stats = result[id];
    if (stats._firstByteWeight > 0) {
      stats.avgFirstByteTimeSeconds = stats._firstByteWeightedSum / stats._firstByteWeight;
    }
    if (stats._durationWeight > 0) {
      stats.avgDurationSeconds = stats._durationWeightedSum / stats._durationWeight;
    }
    if (stats.speedOutputTokens > 0 && stats.speedDurationSeconds > 0) {
      stats.outputTokensPerSecond = stats.speedOutputTokens / stats.speedDurationSeconds;
    }

    delete stats._firstByteWeightedSum;
    delete stats._firstByteWeight;
    delete stats._durationWeightedSum;
    delete stats._durationWeight;
  }

  return result;
}

function toSafeNumber(value) {
  const num = Number(value);
  return Number.isFinite(num) ? num : 0;
}

function toTimestampMs(value) {
  const num = Number(value);
  if (!Number.isFinite(num) || num <= 0) return 0;
  return num < 1e12 ? num * 1000 : num;
}

function toPositiveNumber(value) {
  const num = Number(value);
  if (!Number.isFinite(num) || num <= 0) return 0;
  return num;
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = { loadChannelModelNames, loadChannels, loadChannelsFilterOptions, loadChannelStats };
}
