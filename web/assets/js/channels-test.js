async function loadDefaultTestContent() {
  try {
    const setting = await fetchDataWithAuth('/admin/settings/channel_test_content');
    const firstContent = getFirstConfiguredTestContent(setting?.value);
    if (firstContent) defaultTestContent = firstContent;
  } catch (error) {
    console.warn('Failed to load default test content, using built-in default', error);
  }
}

function getFirstConfiguredTestContent(value) {
  const firstContent = window.TestContent?.firstPipeSeparatedTestContent;
  if (typeof firstContent === 'function') return firstContent(value);
  return String(value ?? '')
    .split('|')
    .map((content) => content.trim())
    .find(Boolean) || '';
}

/**
 * @brief 渠道声明后即直接采用的原生请求协议；其余渠道按模型名推断
 */
const NATIVE_TEST_PROTOCOLS = ['anthropic', 'codex', 'gemini'];

/**
 * @brief 按模型名推断常用请求协议
 * @param model 测试模型名
 * @return claude→anthropic、gemini→gemini、gpt/o 系列/codex→codex，无法判断时为 openai
 */
function modelTestProtocol(model) {
  const name = model.toLowerCase();
  if (name.includes('claude')) return 'anthropic';
  if (name.includes('gemini')) return 'gemini';
  if (/^(gpt|o\d)|codex/.test(name)) return 'codex';
  return 'openai';
}

/**
 * @brief 选择渠道测试的默认请求协议
 * @param channel 渠道；urls[].protocols 为 URL 声明的上游协议
 * @param model 测试模型名
 * @return 渠道声明了 Claude/Codex/Gemini 协议时取其中之一（多个时优先与模型名匹配的），否则按模型名推断
 */
function defaultTestProtocol(channel, model) {
  const declared = (channel.urls || []).flatMap(entry => entry.protocols || []);
  const native = declared.filter(protocol => NATIVE_TEST_PROTOCOLS.includes(protocol));
  const byModel = modelTestProtocol(model);
  if (native.length === 0 || native.includes(byModel)) return byModel;
  return native[0];
}

let testingDecisionChannel = false;
let testingTargetModel = '';
let testingTargetGroup = '';

/**
 * @brief 使用完整请求名打开渠道测试，编辑草稿仍直接采用传入的模型。
 * @param channel 渠道列表行或编辑草稿。
 * @param initialModel 预选的请求模型。
 * @param targetModel 决策渠道的目标模型。
 * @return 是否成功打开测试弹窗的 Promise。
 */
async function testChannel(channel, initialModel = '', targetModel = '') {
  if (!channel) return false;
  const { id, name } = channel;

  let models = channel.model_preview ?? channel.models ?? [];
  if (channel.model_count > models.length) {
    try {
      models = await loadChannelModelNames(channel);
    } catch {
      window.showError(window.t('channels.loadChannelsFailed'));
      return false;
    }
  }
  const modelNames = [...new Set(models
    .map(entry => typeof entry === 'string' ? entry : entry.model)
    .map(model => String(model || '').trim())
    .filter(Boolean))];
  if (modelNames.length === 0) {
    if (window.showError) window.showError(window.t('channels.test.noModels') || 'No models configured for this channel');
    return false;
  }

  const requestedModel = String(initialModel || '').trim();
  if (requestedModel && !modelNames.includes(requestedModel)) {
    if (window.showError) window.showError(window.t('channels.test.modelNotFound'));
    return false;
  }

  testingDecisionChannel = channel.auth_type === 'system_one';
  testingChannelId = id;
  testingTargetModel = String(targetModel || '').trim();
  testingTargetGroup = requestedModel;
  document.getElementById('testChannelName').textContent = name;

  const modelSelect = document.getElementById('channelTestModelSelect');
  const protocolSelect = document.getElementById('testClientProtocolSelect');
  modelSelect.onchange = () => {
    testingTargetModel = '';
    if (!testingDecisionChannel) protocolSelect.value = defaultTestProtocol(channel, modelSelect.value);
  };
  modelSelect.innerHTML = '';
  modelNames.forEach(modelName => {
    const option = document.createElement('option');
    option.value = modelName;
    option.textContent = modelName;
    modelSelect.appendChild(option);
  });
  if (requestedModel) modelSelect.value = requestedModel;

  let apiKeys = [];
  try {
    apiKeys = (await fetchDataWithAuth(`/admin/channels/${id}/keys`)) || [];
  } catch (e) {
    console.error('Failed to fetch API keys', e);
  }

  const keySelect = document.getElementById('testKeySelect');
  const keySelectGroup = document.getElementById('testKeySelectGroup');
  const batchTestBtn = document.getElementById('batchTestBtn');
  const multipleKeys = apiKeys.length > 1;
  const showKeySelect = multipleKeys || apiKeys[0]?.disabled === true;

  keySelectGroup.classList.toggle('hidden', !showKeySelect);
  batchTestBtn.classList.toggle('hidden', !multipleKeys);

  if (showKeySelect) {
    keySelect.innerHTML = '';
    for (const key of apiKeys.slice(0, 10)) {
      const option = document.createElement('option');
      option.value = String(key.key_index);
      const label = `Key ${key.key_index + 1}: ${maskKey(key.api_key)}`;
      const note = key.note.trim();
      option.textContent = note ? `${label} (${note})` : label;
      keySelect.appendChild(option);
    }

    if (apiKeys.length > 10) {
      const hintOption = document.createElement('option');
      hintOption.disabled = true;
      hintOption.textContent = window.t('channels.test.moreKeysHint', { count: apiKeys.length - 10 });
      keySelect.appendChild(hintOption);
    }
  }

  resetTestModal();
  // 决策渠道固定发原生 /v1/systemone，不带 client_protocol（JSON 序列化会省略 undefined）
  testingClientProtocol = testingDecisionChannel ? undefined : defaultTestProtocol(channel, modelSelect.value);
  protocolSelect.disabled = testingDecisionChannel;
  if (testingDecisionChannel) {
    protocolSelect.innerHTML = `<option value="system_one">${escapeHtml(window.t('modelTest.clientProtocolSystemOne'))}</option>`;
    protocolSelect.value = 'system_one';
  } else await window.ProtocolManager.renderProtocolSelect('testClientProtocolSelect', testingClientProtocol);
  const streamInput = document.getElementById('testStreamEnabled');
  streamInput.disabled = testingDecisionChannel;
  if (testingDecisionChannel) streamInput.checked = false;

  document.getElementById('testModal').classList.add('show');
  return true;
}

function closeTestModal() {
  document.getElementById('testModal').classList.remove('show');
  testingChannelId = null;
  testingClientProtocol = 'anthropic';
  testingTargetModel = '';
  testingTargetGroup = '';
}

function resetTestModal() {
  document.getElementById('channelTestProgress').classList.remove('show');
  document.getElementById('batchTestProgress').classList.add('hidden');
  document.getElementById('testResult').classList.remove('show', 'success', 'error');
  document.getElementById('testUpstreamDetailBtn')?.classList.add('hidden');
  document.getElementById('channelRunTestBtn').disabled = false;
  document.getElementById('batchTestBtn').disabled = false;
  document.getElementById('testContentInput').value = defaultTestContent;
  document.getElementById('testConcurrency').value = '10';
}

async function runChannelTest() {
  if (!testingChannelId) return;

  const modelSelect = document.getElementById('channelTestModelSelect');
  const contentInput = document.getElementById('testContentInput');
  const keySelect = document.getElementById('testKeySelect');
  const streamCheckbox = document.getElementById('testStreamEnabled');
  const clientProtocolSelect = document.getElementById('testClientProtocolSelect');
  const keySelectGroup = document.getElementById('testKeySelectGroup');
  const selectedModel = modelSelect.value;
  const testContent = contentInput.value.trim() || defaultTestContent;
  const streamEnabled = !testingDecisionChannel && streamCheckbox.checked;
  testingClientProtocol = testingDecisionChannel ? undefined : (clientProtocolSelect?.value || 'anthropic');

  if (!selectedModel) {
    if (window.showError) window.showError(window.t('channels.test.selectModelRequired'));
    return;
  }

  document.getElementById('channelTestProgress').classList.add('show');
  document.getElementById('testResult').classList.remove('show');
  document.getElementById('channelRunTestBtn').disabled = true;

  try {
    const testRequest = {
      model: selectedModel,
      stream: streamEnabled,
      content: testContent,
      client_protocol: testingClientProtocol
    };
    if (testingTargetModel && selectedModel === testingTargetGroup) {
      testRequest.redirect_model = testingTargetModel;
    }

    if (!keySelectGroup.classList.contains('hidden')) {
      testRequest.key_index = Number.parseInt(keySelect.value, 10);
    }

    const testResult = await fetchDataWithAuth(`/admin/channels/${testingChannelId}/test`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(testRequest)
    });
    displayTestResult(testResult || { success: false, error: window.t('error.emptyResponse') });
  } catch (e) {
    console.error('Test failed', e);

    displayTestResult({
      success: false,
      error: window.t('channels.test.requestFailed') + e.message
    });
  } finally {
    document.getElementById('channelTestProgress').classList.remove('show');
    document.getElementById('channelRunTestBtn').disabled = false;

    await handleChannelUpdateSuccess({ savedChannelId: testingChannelId });
  }
}

async function runBatchTest() {
  if (!testingChannelId) return;

  let apiKeys = [];
  try {
    apiKeys = (await fetchDataWithAuth(`/admin/channels/${testingChannelId}/keys`)) || [];
  } catch (e) {
    console.error('Failed to fetch API keys', e);
  }

  if (apiKeys.length === 0) {
    if (window.showError) window.showError(window.t('channels.test.noApiKey'));
    return;
  }

  const modelSelect = document.getElementById('channelTestModelSelect');
  const contentInput = document.getElementById('testContentInput');
  const streamCheckbox = document.getElementById('testStreamEnabled');
  const clientProtocolSelect = document.getElementById('testClientProtocolSelect');
  const concurrencyInput = document.getElementById('testConcurrency');

  const selectedModel = modelSelect.value;
  const testContent = contentInput.value.trim() || defaultTestContent;
  const streamEnabled = !testingDecisionChannel && streamCheckbox.checked;
  testingClientProtocol = testingDecisionChannel ? undefined : (clientProtocolSelect?.value || 'anthropic');
  const concurrency = Math.max(1, Math.min(50, parseInt(concurrencyInput.value) || 10));

  if (!selectedModel) {
    if (window.showError) window.showError(window.t('channels.test.selectModelRequired'));
    return;
  }

  document.getElementById('channelRunTestBtn').disabled = true;
  document.getElementById('batchTestBtn').disabled = true;

  const progressDiv = document.getElementById('batchTestProgress');
  const counterSpan = document.getElementById('batchTestCounter');
  const progressBar = document.getElementById('batchTestProgressBar');
  const statusDiv = document.getElementById('batchTestStatus');

  progressDiv.classList.remove('hidden');
  document.getElementById('testResult').classList.remove('show');

  let successCount = 0;
  let failedCount = 0;
  const failedKeys = [];
  let completedCount = 0;

  const updateProgress = () => {
    const progress = (completedCount / apiKeys.length * 100).toFixed(0);
    counterSpan.textContent = `${completedCount} / ${apiKeys.length}`;
    progressBar.style.width = `${progress}%`;
    statusDiv.textContent = window.t('channels.test.progressStatus', { completed: completedCount, total: apiKeys.length, concurrency });
  };

  const testSingleKey = async ({ key_index: keyIndex, api_key: apiKey }) => {
    try {
      const testRequest = {
        model: selectedModel,
        stream: streamEnabled,
        content: testContent,
        client_protocol: testingClientProtocol,
        key_index: keyIndex
      };
      if (testingTargetModel && selectedModel === testingTargetGroup) {
        testRequest.redirect_model = testingTargetModel;
      }

      const testResult = await fetchDataWithAuth(`/admin/channels/${testingChannelId}/test`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(testRequest)
      });

      if (testResult.success) {
        successCount++;
      } else {
        failedCount++;
        failedKeys.push({ index: keyIndex, key: maskKey(apiKey), error: testResult.error });
      }
    } catch (e) {
      failedCount++;
      failedKeys.push({ index: keyIndex, key: maskKey(apiKey), error: e.message });
    } finally {
      completedCount++;
      updateProgress();
    }
  };

  updateProgress();

  for (let i = 0; i < apiKeys.length; i += concurrency) {
    await Promise.all(apiKeys.slice(i, i + concurrency).map(testSingleKey));
  }

  displayBatchTestResult(successCount, failedCount, apiKeys.length, failedKeys);

  document.getElementById('channelRunTestBtn').disabled = false;
  document.getElementById('batchTestBtn').disabled = false;

  await handleChannelUpdateSuccess({ savedChannelId: testingChannelId });
}

function displayBatchTestResult(successCount, failedCount, totalCount, failedKeys) {
  const testResultDiv = document.getElementById('testResult');
  const contentDiv = document.getElementById('testResultContent');
  const detailsDiv = document.getElementById('testResultDetails');
  const statusDiv = document.getElementById('batchTestStatus');

  testResultDiv.classList.remove('success', 'error');
  testResultDiv.classList.add('show');

  statusDiv.textContent = window.t('channels.test.completed', { success: successCount, failed: failedCount });

  // 使用模板渲染头部
  const renderHeader = (icon, message) => {
    const header = TemplateEngine.render('tpl-test-result-header', { icon, message });
    contentDiv.innerHTML = '';
    if (header) contentDiv.appendChild(header);
  };

  // 构建失败详情列表
  const buildFailDetails = () => {
    const items = failedKeys.map(({ index, key, error }) => {
      const item = TemplateEngine.render('tpl-batch-fail-item', {
        keyNum: index + 1,
        keyMask: key,
        error: escapeHtml(error)
      });
      return item ? item.outerHTML : '';
    }).join('');
    return `<ul class="batch-test-fail-list">${items}</ul>`;
  };

  if (failedCount === 0) {
    testResultDiv.classList.add('success');
    renderHeader('✅', window.t('channels.test.batchAllSuccess', { count: totalCount }));
    detailsDiv.innerHTML = '';
  } else if (successCount === 0) {
    testResultDiv.classList.add('error');
    renderHeader('❌', window.t('channels.test.batchAllFailed', { count: totalCount }));
    detailsDiv.innerHTML = `<h4 class="batch-test-fail-title">${window.t('channels.test.failDetails')}</h4>${buildFailDetails()}<p class="batch-test-fail-note">${window.t('channels.test.failedKeysAutoCooldown')}</p>`;
  } else {
    testResultDiv.classList.add('success');
    renderHeader('⚠️', window.t('channels.test.batchPartial', { success: successCount, failed: failedCount }));
    detailsDiv.innerHTML = `<p class="batch-test-success-note">✅ ${window.t('channels.test.keysAvailable', { count: successCount })}</p><h4 class="batch-test-fail-title">${window.t('channels.test.failDetails')}</h4>${buildFailDetails()}<p class="batch-test-fail-note">${window.t('channels.test.failedKeysAutoCooldown')}</p>`;
  }
}

function displayTestResult(result) {
  const testResultDiv = document.getElementById('testResult');
  const contentDiv = document.getElementById('testResultContent');
  const detailsDiv = document.getElementById('testResultDetails');
  const upstreamDetailBtn = document.getElementById('testUpstreamDetailBtn');

  testResultDiv.classList.remove('success', 'error');
  testResultDiv.classList.add('show');

  // 使用模板渲染头部
  const renderHeader = (icon, message) => {
    const header = TemplateEngine.render('tpl-test-result-header', { icon, message });
    contentDiv.innerHTML = '';
    if (header) contentDiv.appendChild(header);
  };

  // 渲染响应区块
  const renderResponseSection = (title, content, display = 'none', hasToggle = true) => {
    const contentId = `response-${Date.now()}-${Math.random().toString(36).substr(2, 9)}`;
    const toggleBtn = hasToggle
      ? `<button type="button" class="toggle-btn" data-action="toggle-channel-test-response" data-response-target="${contentId}">${window.t('channels.test.toggleResponse')}</button>`
      : '';
    const section = TemplateEngine.render('tpl-response-section', {
      title,
      toggleBtn,
      contentId,
      display,
      content: escapeHtml(content)
    });
    return section ? section.outerHTML : '';
  };

  if (result.success) {
    testResultDiv.classList.add('success');
    renderHeader('✅', result.message || window.t('channels.test.apiTestSuccess'));

    let details = `${window.t('channels.test.responseTime')}: ${result.duration_ms}ms`;
    if (result.status_code) {
      details += ` | ${window.t('channels.test.statusCode')}: ${result.status_code}`;
    }

    if (result.response_text) {
      details += renderResponseSection(window.t('channels.test.apiResponseContent'), result.response_text, 'block', false);
    }

    if (result.api_response) {
      details += renderResponseSection(window.t('channels.test.fullApiResponse'), JSON.stringify(result.api_response, null, 2));
    } else if (result.raw_response) {
      details += renderResponseSection(window.t('channels.test.rawResponse'), result.raw_response);
    }

    detailsDiv.innerHTML = details;
  } else {
    testResultDiv.classList.add('error');
    renderHeader('❌', window.t('channels.msg.testFailed'));

    // [FIX] Escape result.error to prevent XSS
    let details = escapeHtml(result.error || window.t('error.unknown'));
    if (result.duration_ms) {
      details += `<br>${window.t('channels.test.responseTime')}: ${result.duration_ms}ms`;
    }
    if (result.status_code) {
      details += ` | ${window.t('channels.test.statusCode')}: ${result.status_code}`;
    }

    if (result.api_error) {
      details += renderResponseSection(window.t('channels.test.fullErrorResponse'), JSON.stringify(result.api_error, null, 2), 'block');
    }
    if (typeof result.raw_response !== 'undefined') {
      details += renderResponseSection(window.t('channels.test.rawErrorResponse'), result.raw_response || window.t('channels.test.noResponseBody'), 'block');
    }
    if (result.response_headers) {
      details += renderResponseSection(window.t('channels.test.responseHeaders'), JSON.stringify(result.response_headers, null, 2), 'block');
    }

    detailsDiv.innerHTML = details;
  }

  // 缓存上游详情数据供 Modal 使用
  window._lastTestUpstreamData = result.upstream_request_url ? {
    method: 'POST',
    url: result.upstream_request_url,
    requestHeaders: result.upstream_request_headers,
    requestBody: result.upstream_request_body,
    statusCode: result.status_code,
    responseHeaders: result.response_headers,
    responseBody: result.upstream_response_body || result.raw_response
  } : null;
  upstreamDetailBtn?.classList.toggle('hidden', !window._lastTestUpstreamData);
}

if (typeof module !== 'undefined' && module.exports) {
  module.exports = { loadDefaultTestContent, testChannel, runChannelTest, runBatchTest };
}
