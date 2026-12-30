// 流量统计页：实时速率与曲线（3 秒轮询）、历史合计/趋势/排行
(function () {
  const POLL_INTERVAL_MS = 3000;
  const FILTER_KEY = 'traffic.filters';
  const GROUPS = ['channel', 'request_model', 'forward_model', 'token', 'protocol'];
  const CHANNEL_GROUPS = ['channel', 'forward_model'];

  /**
   * @brief 按登录身份确定可见的渠道、令牌控件与排行维度
   * @param session apiToken 为令牌用户登录；hideChannels 为隐藏渠道信息
   * @return channels、tokens 表示对应筛选是否可用，groups 为可用排行维度，首项为默认值
   */
  function resolveTrafficAccess({ apiToken, hideChannels }) {
    const channels = !hideChannels;
    const tokens = !apiToken;
    return {
      channels,
      tokens,
      groups: GROUPS.filter((group) => (channels || !CHANNEL_GROUPS.includes(group)) && (tokens || group !== 'token'))
    };
  }

  /**
   * @brief 组装历史与排行接口的维度筛选参数
   * @param filters 页面筛选值
   * @param access resolveTrafficAccess 的结果
   * @return 只含当前身份允许的非空维度，不含时间范围
   */
  function buildTrafficParams(filters, access) {
    const params = new URLSearchParams();
    const forward = filters.modelView === 'forward';
    if (access.channels && filters.channelId) params.set('channel_id', filters.channelId);
    if (filters.model && (access.channels || !forward)) {
      if (forward) params.set('model_view', 'forward');
      params.set('model', filters.model);
    }
    if (access.tokens && filters.authToken) params.set('auth_token_id', filters.authToken);
    if (filters.protocol) params.set('protocol', filters.protocol);
    if (filters.source) params.set('source', filters.source);
    return params;
  }

  /**
   * @brief 启动实时轮询：页面可见时立即加载并每 3 秒刷新，隐藏时停止
   * @param load 单次加载函数，须自行处理错误
   * @param doc 提供 hidden 与 visibilitychange 的文档对象
   * @note 上一次加载未结束时跳过本轮，避免旧响应覆盖新响应
   */
  function startTrafficPolling(load, doc) {
    let timer = null;
    let busy = false;
    const tick = async () => {
      if (busy) return;
      busy = true;
      try {
        await load();
      } finally {
        busy = false;
      }
    };
    const sync = () => {
      clearInterval(timer);
      if (doc.hidden) return;
      tick();
      timer = setInterval(tick, POLL_INTERVAL_MS);
    };
    doc.addEventListener('visibilitychange', sync);
    sync();
  }

  if (typeof module !== 'undefined' && module.exports) {
    module.exports = { resolveTrafficAccess, buildTrafficParams, startTrafficPolling };
  }
  if (typeof window === 'undefined') return;

  const FILTER_FIELDS = [
    { key: 'range', queryKeys: ['range'], defaultValue: 'today' },
    { key: 'startTime', queryKeys: ['start_time'], defaultValue: '' },
    { key: 'endTime', queryKeys: ['end_time'], defaultValue: '' },
    { key: 'protocol', queryKeys: ['protocol'], defaultValue: '' },
    { key: 'channelId', queryKeys: ['channel_id'], defaultValue: '' },
    { key: 'modelView', queryKeys: ['model_view'], defaultValue: 'request' },
    { key: 'model', queryKeys: ['model'], defaultValue: '' },
    { key: 'authToken', queryKeys: ['auth_token_id'], defaultValue: '' },
    { key: 'source', queryKeys: ['source'], defaultValue: '' },
    { key: 'granularity', queryKeys: ['granularity'], defaultValue: '' },
    { key: 'groupBy', queryKeys: ['group_by'], defaultValue: '' }
  ];
  const PROTOCOL_LABEL_KEYS = {
    anthropic: 'modelTest.clientProtocolAnthropic',
    codex: 'modelTest.clientProtocolCodex',
    openai: 'modelTest.clientProtocolOpenAI',
    gemini: 'modelTest.clientProtocolGemini',
    system_one: 'modelTest.clientProtocolSystemOne'
  };
  // 筛选控件 ID 与筛选值的对应关系
  const SELECTS = {
    f_client_protocol: 'protocol',
    f_channel_id: 'channelId',
    f_model_view: 'modelView',
    f_model: 'model',
    f_auth_token: 'authToken',
    f_source: 'source'
  };

  let access = null;
  let filters = null;
  let options = { channels: [], tokens: [], request_models: [], forward_models: [], sources: [] };
  let realtime = null;
  let historyData = null;
  let ranking = null;
  let liveChart = null;
  let historyChart = null;
  const sequence = { options: 0, history: 0, ranking: 0 };

  const el = (id) => document.getElementById(id);
  const t = (key, params) => window.t(key, params);
  const formatTime = (seconds) => window.formatMonthDayTime(seconds * 1000);
  const inBytes = (bytes) => bytes.client_in + bytes.upstream_in;
  const outBytes = (bytes) => bytes.client_out + bytes.upstream_out;
  const protocolLabel = (value) => (PROTOCOL_LABEL_KEYS[value] ? t(PROTOCOL_LABEL_KEYS[value]) : value);

  function setText(id, value) {
    el(id).textContent = value;
  }

  function showError(id, error) {
    const node = el(id);
    node.textContent = error ? `${t('traffic.loadFailed')}: ${error.message}` : '';
    node.classList.toggle('hidden', !error);
  }

  function timeParams() {
    return new URLSearchParams(window.buildDateRangeQuery(filters.range, {
      startMs: Number(filters.startTime),
      endMs: Number(filters.endTime)
    }));
  }

  function queryURL(endpoint, extra) {
    const params = timeParams();
    buildTrafficParams(filters, access).forEach((value, key) => params.set(key, value));
    Object.entries(extra).forEach(([key, value]) => { if (value) params.set(key, value); });
    return `/dashboard/traffic/${endpoint}?${params}`;
  }

  /**
   * @brief 请求一个页面区块的数据，丢弃已被更新请求取代的响应
   * @param kind 区块名
   * @param url 接口地址
   * @param render 成功时接收数据
   * @param fail 失败时接收错误
   */
  async function loadLatest(kind, url, render, fail) {
    const current = ++sequence[kind];
    try {
      const data = await window.fetchDataWithAuth(url);
      if (current === sequence[kind]) render(data);
    } catch (error) {
      if (current === sequence[kind]) fail(error);
    }
  }

  function chartColors() {
    const style = getComputedStyle(document.body);
    return [style.getPropertyValue('--traffic-in').trim(), style.getPropertyValue('--traffic-out').trim()];
  }

  /**
   * @brief 生成入站/出站双序列图表配置
   * @param labels 横轴标签
   * @param series 入站与出站两组数值
   * @param format 纵轴与提示框的数值格式化函数
   * @param seriesStyle 两组序列共用的 ECharts 样式
   * @return ECharts option
   */
  function chartOption(labels, series, format, seriesStyle) {
    const theme = window.getChartTheme();
    const names = [t('traffic.in'), t('traffic.out')];
    return {
      color: chartColors(),
      animation: false,
      backgroundColor: 'transparent',
      grid: { left: 8, right: 16, top: 40, bottom: 8, containLabel: true },
      legend: { top: 8, data: names, textStyle: { color: theme.text } },
      tooltip: {
        trigger: 'axis',
        confine: true,
        backgroundColor: theme.tooltipBg,
        borderColor: theme.tooltipBorder,
        textStyle: { color: theme.tooltipText },
        valueFormatter: format
      },
      xAxis: {
        type: 'category',
        data: labels,
        boundaryGap: seriesStyle.type === 'bar',
        axisLine: { lineStyle: { color: theme.axisLine } },
        axisTick: { show: false },
        axisLabel: { color: theme.mutedText, hideOverlap: true }
      },
      yAxis: {
        type: 'value',
        // 全零或极小值时避免刻度全部落在格式化精度以下
        minInterval: 1000,
        axisLabel: { color: theme.mutedText, formatter: format },
        splitLine: { lineStyle: { color: theme.splitLine } }
      },
      series: series.map((data, index) => ({ name: names[index], data, ...seriesStyle }))
    };
  }

  function renderRealtime() {
    if (!realtime) return;
    const { rate, today_peak: peak, today, curve, curve_since: since } = realtime;
    setText('traffic-rate-in', window.formatTrafficRate(rate.in));
    setText('traffic-rate-out', window.formatTrafficRate(rate.out));
    setText('traffic-today-peak-in', window.formatTrafficPeak(peak.in));
    setText('traffic-today-peak-out', window.formatTrafficPeak(peak.out));
    setText('traffic-today-total', window.formatTrafficBytes(inBytes(today) + outBytes(today)));
    setText('traffic-today-split', `${t('traffic.in')} ${window.formatTrafficBytes(inBytes(today))} · ${t('traffic.out')} ${window.formatTrafficBytes(outBytes(today))}`);

    const labels = curve.map((_, index) => new Date((since + index) * 1000).toLocaleTimeString(undefined, { hour12: false }));
    liveChart.setOption(chartOption(
      labels,
      [curve.map((point) => point.in), curve.map((point) => point.out)],
      window.formatTrafficRate,
      { type: 'line', showSymbol: false, lineStyle: { width: 2 }, areaStyle: { opacity: 0.1 } }
    ));
  }

  async function loadRealtime() {
    try {
      realtime = await window.fetchDataWithAuth('/dashboard/traffic/realtime');
      showError('traffic-realtime-error', null);
      renderRealtime();
    } catch (error) {
      showError('traffic-realtime-error', error);
    }
  }

  function coverageText(data) {
    const start = formatTime(data.collection_started_at);
    let text;
    if (!data.covered_since) {
      text = t('traffic.notCollected', { start });
    } else if (data.collection_started_at > data.since) {
      text = t('traffic.partialCoverage', { since: formatTime(data.covered_since), until: formatTime(data.covered_until), start });
    } else {
      text = t('traffic.collectionStart', { start });
    }
    return data.granularities.includes('hour') ? text : `${text} · ${t('traffic.dayOnly')}`;
  }

  function renderHistory() {
    if (!historyData) return;
    const collected = Boolean(historyData.covered_since);
    const { totals, peak } = historyData;
    // 未采集与零流量区分：整段早于采集起点时显示「—」
    const bytes = (value) => (collected ? window.formatTrafficBytes(value) : '—');
    // 渠道与转发模型只归属上游侧，客户端侧不适用而非零流量
    const params = buildTrafficParams(filters, access);
    const upstreamOnly = params.has('channel_id') || params.get('model_view') === 'forward';
    const sides = (client, upstream) => `${t('traffic.client')} ${upstreamOnly ? '—' : bytes(client)} · ${t('traffic.upstream')} ${bytes(upstream)}`;

    setText('traffic-coverage', coverageText(historyData));
    setText('traffic-total', bytes(inBytes(totals) + outBytes(totals)));
    setText('traffic-total-in', bytes(inBytes(totals)));
    setText('traffic-total-out', bytes(outBytes(totals)));
    setText('traffic-in-sides', sides(totals.client_in, totals.upstream_in));
    setText('traffic-out-sides', sides(totals.client_out, totals.upstream_out));

    const peakText = (value) => {
      if (!collected) return '—';
      return peak.available ? window.formatTrafficPeak(value) : t('traffic.unavailable');
    };
    setText('traffic-peak-in', peakText(peak.in));
    setText('traffic-peak-out', peakText(peak.out));
    setText('traffic-peak-note', peak.available ? t('traffic.peakNote') : t('traffic.peakUnavailable'));

    el('traffic-granularity').querySelectorAll('[data-granularity]').forEach((button) => {
      const active = button.dataset.granularity === historyData.granularity;
      button.classList.toggle('active', active);
      button.setAttribute('aria-pressed', String(active));
      button.disabled = !historyData.granularities.includes(button.dataset.granularity);
    });

    const labels = historyData.series.map((point) => {
      const label = formatTime(point.at);
      return historyData.granularity === 'day' ? label.slice(0, 5) : label;
    });
    historyChart.setOption(chartOption(
      labels,
      [historyData.series.map((point) => inBytes(point.bytes)), historyData.series.map((point) => outBytes(point.bytes))],
      window.formatTrafficBytes,
      { type: 'bar', barMaxWidth: 24, barGap: '20%', itemStyle: { borderRadius: [4, 4, 0, 0] } }
    ), true);
  }

  function rankName(row, groupBy) {
    if (groupBy === 'protocol') return protocolLabel(row.key) || t('traffic.unknown');
    if (groupBy === 'channel' || groupBy === 'token') {
      const name = row.name || `#${row.key}`;
      return row.deleted ? `${name}${t('traffic.deletedSuffix')}` : name;
    }
    return row.name || row.key || t('traffic.unknown');
  }

  function tableRow(cells, rowClass) {
    const labels = ['traffic.name', 'traffic.inbound', 'traffic.outbound', 'traffic.sum', 'traffic.share'];
    const tr = document.createElement('tr');
    tr.className = `mobile-card-row ${rowClass}`.trim();
    cells.forEach((value, index) => {
      const td = document.createElement('td');
      td.dataset.mobileLabel = t(labels[index]);
      td.textContent = value;
      tr.appendChild(td);
    });
    return tr;
  }

  function tableMessage(text) {
    const tr = document.createElement('tr');
    const td = document.createElement('td');
    td.colSpan = 5;
    td.className = 'empty-state';
    td.textContent = text;
    tr.appendChild(td);
    return tr;
  }

  function renderRanking() {
    if (!ranking) return;
    const { rows, totals, denominator, group_by: groupBy } = ranking;
    const denominatorTotal = inBytes(denominator) + outBytes(denominator);
    const nodes = rows.map((row) => {
      const total = inBytes(row.bytes) + outBytes(row.bytes);
      return tableRow([
        rankName(row, groupBy),
        window.formatTrafficBytes(inBytes(row.bytes)),
        window.formatTrafficBytes(outBytes(row.bytes)),
        window.formatTrafficBytes(total),
        window.formatPercent(denominatorTotal ? total / denominatorTotal : null)
      ], '');
    });
    // 渠道与转发模型只归属上游侧，客户端侧单列且不计入占比
    if (CHANNEL_GROUPS.includes(groupBy) && totals.client_in + totals.client_out > 0) {
      nodes.push(tableRow([
        t('traffic.clientSide'),
        window.formatTrafficBytes(totals.client_in),
        window.formatTrafficBytes(totals.client_out),
        window.formatTrafficBytes(totals.client_in + totals.client_out),
        '—'
      ], 'traffic-client-row'));
    }
    el('traffic-rank-body').replaceChildren(...(nodes.length ? nodes : [tableMessage(t('traffic.noData'))]));
  }

  function loadHistory() {
    return loadLatest('history', queryURL('history', { granularity: filters.granularity }), (data) => {
      historyData = data;
      showError('traffic-history-error', null);
      renderHistory();
    }, (error) => showError('traffic-history-error', error));
  }

  function loadRanking() {
    return loadLatest('ranking', queryURL('ranking', { group_by: filters.groupBy }), (data) => {
      ranking = data;
      renderRanking();
    }, (error) => {
      ranking = null;
      el('traffic-rank-body').replaceChildren(tableMessage(`${t('traffic.loadFailed')}: ${error.message}`));
    });
  }

  /**
   * @brief 重填下拉选项并保持当前选中值
   * @param id select 元素 ID
   * @param allLabel 空值选项文本
   * @param entries 选项列表，每项为 [值, 文本]
   */
  function fillSelect(id, allLabel, entries) {
    const value = filters[SELECTS[id]];
    // 当前时段没有出现过的已选值仍需可见，否则下拉显示会与实际筛选不一致
    if (value && !entries.some(([entry]) => entry === value)) entries.push([value, value]);
    const select = el(id);
    select.replaceChildren(...[['', allLabel], ...entries].map(([entry, label]) => new Option(label, entry)));
    select.value = value;
  }

  function entityEntries(entities) {
    return entities.map((entity) => {
      const name = entity.name || `#${entity.id}`;
      return [String(entity.id), entity.deleted ? `${name}${t('traffic.deletedSuffix')}` : name];
    });
  }

  function renderOptions() {
    const models = filters.modelView === 'forward' ? options.forward_models : options.request_models;
    fillSelect('f_channel_id', t('stats.allChannels'), entityEntries(options.channels));
    fillSelect('f_model', t('trend.allModels'), models.map((name) => [name, name]));
    fillSelect('f_auth_token', t('stats.allTokens'), entityEntries(options.tokens));
    fillSelect('f_source', t('traffic.allSources'), options.sources.map((source) => [source, t(`traffic.source.${source}`)]));
  }

  function loadOptions() {
    return loadLatest('options', `/dashboard/traffic/filter-options?${timeParams()}`, (data) => {
      options = data;
      renderOptions();
    }, (error) => showError('traffic-history-error', error));
  }

  function persist() {
    window.persistFilterState({
      key: FILTER_KEY,
      values: filters,
      pathname: location.pathname,
      fields: FILTER_FIELDS,
      historyMethod: 'replaceState'
    });
  }

  function reload() {
    persist();
    loadHistory();
    loadRanking();
  }

  function markGroup() {
    el('traffic-group').querySelectorAll('[data-group]').forEach((button) => {
      const active = button.dataset.group === filters.groupBy;
      button.classList.toggle('active', active);
      button.setAttribute('aria-pressed', String(active));
    });
  }

  function restoreFilters() {
    const restored = window.FilterState.restore({
      search: location.search,
      savedFilters: window.FilterState.load(FILTER_KEY),
      fields: FILTER_FIELDS
    });
    filters = Object.fromEntries(FILTER_FIELDS.map(({ key }) => [key, restored[key] || '']));
    if (!access.channels && filters.modelView === 'forward') {
      filters.model = '';
      filters.modelView = 'request';
    }
    if (!access.groups.includes(filters.groupBy)) filters.groupBy = access.groups[0];
  }

  function bindControls() {
    window.initSavedDateRangeFilter({
      selectId: 'f_hours',
      defaultValue: 'today',
      restoredValue: filters.range,
      includeCustom: true,
      customRange: filters.range === 'custom' ? { startMs: Number(filters.startTime), endMs: Number(filters.endTime) } : null,
      customPickerContainerId: 'f_hours_custom_range_host',
      onChange(range, customRange) {
        filters.range = range;
        filters.startTime = range === 'custom' ? String(customRange.startMs) : '';
        filters.endTime = range === 'custom' ? String(customRange.endMs) : '';
        loadOptions();
        reload();
      }
    });

    Object.entries(SELECTS).forEach(([id, key]) => {
      const select = el(id);
      select.value = filters[key];
      select.addEventListener('change', () => {
        filters[key] = select.value;
        if (key === 'modelView') {
          filters.model = '';
          renderOptions();
        }
        reload();
      });
    });

    el('btn_filter').addEventListener('click', () => {
      loadOptions();
      reload();
    });
    el('btn_clear_filters').addEventListener('click', () => {
      FILTER_FIELDS.filter(({ key }) => key !== 'groupBy').forEach(({ key, defaultValue }) => { filters[key] = defaultValue; });
      el('f_hours').value = filters.range;
      Object.entries(SELECTS).forEach(([id, key]) => { el(id).value = filters[key]; });
      renderOptions();
      loadOptions();
      reload();
    });

    el('traffic-granularity').addEventListener('click', (event) => {
      const button = event.target.closest('[data-granularity]');
      if (!button) return;
      filters.granularity = button.dataset.granularity;
      persist();
      loadHistory();
    });
    el('traffic-group').addEventListener('click', (event) => {
      const button = event.target.closest('[data-group]');
      if (!button) return;
      filters.groupBy = button.dataset.group;
      markGroup();
      persist();
      loadRanking();
    });
  }

  function applyAccess() {
    const hideFilter = (id) => el(id).closest('.filter-group').classList.add('hidden');
    if (!access.channels) {
      hideFilter('f_channel_id');
      hideFilter('f_model_view');
    }
    if (!access.tokens) hideFilter('f_auth_token');
    el('traffic-group').querySelectorAll('[data-group]').forEach((button) => {
      button.classList.toggle('hidden', !access.groups.includes(button.dataset.group));
    });
  }

  function renderAll() {
    renderRealtime();
    renderHistory();
    renderRanking();
  }

  window.initPageBootstrap({
    topbarKey: 'traffic',
    run: () => {
      access = resolveTrafficAccess({
        apiToken: window.isAPITokenRole(),
        hideChannels: window.shouldHideChannels()
      });
      restoreFilters();
      applyAccess();
      liveChart = window.echarts.init(el('traffic-live-chart'));
      historyChart = window.echarts.init(el('traffic-history-chart'));
      renderOptions();
      bindControls();
      markGroup();

      window.addEventListener('resize', () => {
        liveChart.resize();
        historyChart.resize();
      });
      window.addEventListener('ccload:themechange', renderAll);
      window.i18n.onLocaleChange(() => {
        renderOptions();
        renderAll();
      });

      loadOptions();
      reload();
      startTrafficPolling(loadRealtime, document);
    }
  });
})();
