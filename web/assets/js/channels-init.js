function highlightFromHash() {
  const m = (location.hash || '').match(/^#channel-(\d+)$/);
  if (!m) return;
  const el = document.getElementById(`channel-${m[1]}`);
  if (!el) return;
  el.scrollIntoView({ behavior: 'smooth', block: 'center' });
  const prev = el.style.boxShadow;
  el.style.transition = 'box-shadow 0.3s ease, background 0.3s ease';
  el.style.boxShadow = '0 0 0 3px rgba(59,130,246,0.35), 0 10px 25px rgba(59,130,246,0.20)';
  el.style.background = 'rgba(59,130,246,0.06)';
  setTimeout(() => {
    el.style.boxShadow = prev || '';
    el.style.background = '';
  }, 1600);
}

async function getTargetChannel() {
  const params = new URLSearchParams(location.search);
  const channelId = params.get('id');
  if (!channelId) return null;

  try {
    return await fetchDataWithAuth(`/admin/channels/${channelId}`);
  } catch (e) {
    console.error('Failed to get target channel:', e);
    return null;
  }
}

const CHANNELS_FILTER_KEY = 'channels.filters';

function saveChannelsFilters() {
  try {
    localStorage.setItem(CHANNELS_FILTER_KEY, JSON.stringify({
      status: filters.status,
      authType: filters.authType,
      model: filters.model,
      modelExact: filters.modelExact,
      search: filters.search,
      searchExact: filters.searchExact,
      page: channelsCurrentPage
    }));
  } catch (_) {}
}

function loadChannelsFilters() {
  try {
    const saved = localStorage.getItem(CHANNELS_FILTER_KEY);
    if (saved) return JSON.parse(saved);
  } catch (_) {}
  return null;
}

function updateChannelsPagination() {
  const currentPageEl = document.getElementById('channels_current_page');
  const totalPagesEl = document.getElementById('channels_total_pages');
  const firstBtn = document.getElementById('channels_first_page');
  const prevBtn = document.getElementById('channels_prev_page');
  const nextBtn = document.getElementById('channels_next_page');
  const lastBtn = document.getElementById('channels_last_page');

  if (currentPageEl) currentPageEl.textContent = String(channelsCurrentPage);
  if (totalPagesEl) totalPagesEl.textContent = String(channelsTotalPages);

  const disablePrev = channelsCurrentPage <= 1;
  const disableNext = channelsCurrentPage >= channelsTotalPages;
  if (firstBtn) firstBtn.disabled = disablePrev;
  if (prevBtn) prevBtn.disabled = disablePrev;
  if (nextBtn) nextBtn.disabled = disableNext;
  if (lastBtn) lastBtn.disabled = disableNext;
}

function firstChannelsPage() {
  if (channelsCurrentPage <= 1) return;
  channelsCurrentPage = 1;
  saveChannelsFilters();
  loadChannels();
}

function prevChannelsPage() {
  if (channelsCurrentPage <= 1) return;
  channelsCurrentPage--;
  saveChannelsFilters();
  loadChannels();
}

function nextChannelsPage() {
  if (channelsCurrentPage >= channelsTotalPages) return;
  channelsCurrentPage++;
  saveChannelsFilters();
  loadChannels();
}

function lastChannelsPage() {
  if (channelsCurrentPage >= channelsTotalPages) return;
  channelsCurrentPage = channelsTotalPages;
  saveChannelsFilters();
  loadChannels();
}

function jumpChannelsPage() {
  const input = document.getElementById('channels_jump_page');
  if (!input) return;
  const page = parseInt(input.value, 10);
  if (!Number.isFinite(page) || page < 1 || page > channelsTotalPages) {
    input.value = '';
    return;
  }
  if (page !== channelsCurrentPage) {
    channelsCurrentPage = page;
    saveChannelsFilters();
    loadChannels();
  }
  input.value = '';
}

function closeChannelPageMenus(except) {
  document.querySelectorAll('.channel-page-menu.is-open').forEach((menu) => {
    if (menu === except) return;
    menu.classList.remove('is-open');
    const trigger = menu.querySelector('.channel-page-menu__trigger');
    if (trigger) trigger.setAttribute('aria-expanded', 'false');
  });
}

// 页头「导入 / 更多操作 / 添加渠道」下拉：菜单项沿用原按钮 ID，业务事件仍由各模块按 ID 绑定。
let channelPageMenusBound = false;

function initChannelPageMenus() {
  if (channelPageMenusBound) return;
  channelPageMenusBound = true;
  document.querySelectorAll('[data-provider-icon]').forEach((el) => {
    el.innerHTML = window.channelProviderIconSVG?.(el.dataset.authType) || '';
  });
  document.addEventListener('click', (e) => {
    const trigger = e.target.closest('.channel-page-menu__trigger');
    if (trigger) {
      const menu = trigger.closest('.channel-page-menu');
      const open = !menu.classList.contains('is-open');
      closeChannelPageMenus(menu);
      menu.classList.toggle('is-open', open);
      trigger.setAttribute('aria-expanded', String(open));
      return;
    }
    if (e.target.closest('.channel-page-menu__item') || !e.target.closest('.channel-page-menu__panel')) {
      closeChannelPageMenus();
    }
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape') closeChannelPageMenus();
  });
}

/**
 * @brief 在页面节点就绪后绑定公共渠道操作及提供商认证入口。
 * @note 注册 DOM 事件并初始化交互组件，Loomy 登录复用同一页面生命周期。
 */
function initChannelsPageActions() {
  initChannelPageMenus();
  if (typeof setupLoomyActions === 'function') setupLoomyActions();
  if (typeof initChannelEditorActions === 'function') {
    initChannelEditorActions();
  }
  if (typeof setupOAuthActions === 'function') {
    setupOAuthActions();
  }

  if (typeof window.initDelegatedActions === 'function') {
    window.initDelegatedActions({
      boundKey: 'channelsPageActionsBound',
      click: {
        'show-add-modal': () => showAddModal(),
        'open-opencode-channel': () => openOpenCodeChannelDialog(),
        'close-opencode-channel': () => closeOpenCodeChannelDialog(),
        'open-decision-channel': () => openDecisionChannelDialog(),
        'close-decision-channel': () => closeDecisionChannelDialog(),
        'retry-load-channels': (button) => {
          button.disabled = true;
          void reloadChannelsList();
        },
        'first-channels-page': () => firstChannelsPage(),
        'prev-channels-page': () => prevChannelsPage(),
        'next-channels-page': () => nextChannelsPage(),
        'last-channels-page': () => lastChannelsPage(),
        'batch-enable-channels': () => batchEnableSelectedChannels(),
        'batch-disable-channels': () => batchDisableSelectedChannels(),
        'batch-delete-channels': () => batchDeleteSelectedChannels(),
        'batch-export-channels': () => exportSelectedChannelsCSV(),
        'batch-refresh-oauth-usage': () => batchRefreshSelectedOAuthUsage(),
        'batch-checkin-codebuddy': () => batchCheckInSelectedCodeBuddy(),
        'batch-refresh-channels-merge': () => batchRefreshSelectedChannelsMerge(),
        'batch-refresh-channels-replace': () => batchRefreshSelectedChannelsReplace(),
        'batch-set-protocol-mode': () => batchSetSelectedChannelsProtocolMode(),
        'batch-set-priority': () => batchSetSelectedChannelsPriority(),
        'batch-set-weight': () => batchSetSelectedChannelsWeight(),
        'batch-set-cost-multiplier': () => batchSetSelectedChannelsCostMultiplier(),
        'batch-set-rpm-limit': () => batchSetSelectedChannelsRPMLimit(),
        'batch-set-max-concurrency': () => batchSetSelectedChannelsMaxConcurrency(),
        'batch-set-daily-cost-limit': () => batchSetSelectedChannelsDailyCostLimit(),
        'batch-clear-cooldowns': () => batchClearSelectedChannelCooldowns(),
        'clear-selected-channels': () => clearSelectedChannels(),
        'close-sort-modal': () => closeSortModal(),
        'save-sort-order': () => saveSortOrder()
      }
    });
  }

  const jumpPageInput = document.getElementById('channels_jump_page');
  if (jumpPageInput && !jumpPageInput.dataset.bound) {
    jumpPageInput.addEventListener('keydown', (event) => {
      if (event.key === 'Enter') {
        jumpChannelsPage();
      }
    });
    jumpPageInput.dataset.bound = '1';
  }

  // 每页显示数量输入框
  const pageSizeInput = document.getElementById('channels_page_size');
  if (pageSizeInput && !pageSizeInput.dataset.bound) {
    const applyPageSize = () => {
      const newSize = normalizeChannelsPageSize(pageSizeInput.value);
      pageSizeInput.value = String(newSize);
      localStorage.setItem('channels.pageSize', String(newSize));
      if (newSize === channelsPageSize) return;

      channelsPageSize = newSize;
      channelsCurrentPage = 1;
      saveChannelsFilters();
      loadChannels();
    };

    pageSizeInput.value = String(channelsPageSize);
    pageSizeInput.addEventListener('change', applyPageSize);
    pageSizeInput.addEventListener('keydown', (event) => {
      if (event.key === 'Enter') {
        event.preventDefault();
        applyPageSize();
      }
    });
    pageSizeInput.dataset.bound = '1';
  }
}

function applyChannelsAccessMode() {
  const readOnly = isTokenChannelsReadOnly();
  document.body.classList.toggle('channels-readonly', readOnly);
  for (const id of ['channelImportMenu', 'channelAddGroup', 'oauthCredentialCleanupOpenBtn', 'batchFloatingMenu']) {
    const el = document.getElementById(id);
    if (el) el.hidden = readOnly;
  }
  if (readOnly) channelStatsRange = 'today';
  return readOnly;
}

window.initPageBootstrap({
  topbarKey: 'channels',
  /**
   * @brief 初始化渠道页权限、筛选和首屏数据。
   * @return Promise<void>：首屏初始化及后续刷新监听注册完成。
   * @throw Error 权限或首屏数据加载及初始化依赖失败时。
   * @note 恢复持久筛选；无效认证类型退回 all，加载列表与统计并注册自动刷新。
   */
  run: async () => {
    const readOnly = applyChannelsAccessMode();
    initChannelsPageActions();
    setupFilterListeners();
    setupImportExport();
    setupKeyImportPreview();
    setupModelImportPreview();
    if (typeof initChannelFormDirtyTracking === 'function') {
      initChannelFormDirtyTracking();
    }
    window.guardUnsavedChanges(() =>
      Boolean(document.getElementById('channelModal')?.classList.contains('show')) && channelFormDirty);
    if (typeof updateBatchChannelSelectionUI === 'function') {
      updateBatchChannelSelectionUI();
    }

    // 并行化第一批：协议下拉初始化、目标渠道查询与管理员设置请求同时发起
    const savedFilters = loadChannelsFilters();
    channelsCurrentPage = Math.max(1, parseInt(savedFilters?.page, 10) || 1);
    const [, targetChannel] = await Promise.all([
      ensureProtocolTransformModeCombobox('auto'),
      readOnly ? null : getTargetChannel(),
      ...(readOnly ? [] : [loadDefaultTestContent(), loadChannelStatsRange()])
    ]);
    const urlChannelId = new URLSearchParams(location.search).get('id');
    if (urlChannelId) {
      filters.status = 'all';
      filters.authType = 'all';
      filters.model = 'all';
      filters.modelExact = false;
      filters.search = targetChannel?.name || '';
      filters.searchExact = Boolean(filters.search);
      channelsCurrentPage = 1;
      document.getElementById('statusFilter').value = 'all';
      if (typeof channelAuthTypeFilterCombobox !== 'undefined' && channelAuthTypeFilterCombobox) {
        channelAuthTypeFilterCombobox.setValue('all', channelAuthTypeFilterLabel('all'));
      } else {
        const authTypeFilterEl = document.getElementById('channelAuthTypeFilter');
        if (authTypeFilterEl) authTypeFilterEl.value = channelAuthTypeFilterLabel('all');
      }
      if (typeof modelFilterCombobox !== 'undefined' && modelFilterCombobox) {
        modelFilterCombobox.setValue('all', modelFilterInputValueFromFilterValue('all'));
      } else {
        const modelFilterEl = document.getElementById('modelFilter');
        if (modelFilterEl) modelFilterEl.value = modelFilterInputValueFromFilterValue('all');
      }
      const searchInputEl = document.getElementById('searchInput');
      if (searchInputEl) {
        const allLabel = (window.t && window.t('channels.channelNameAll')) || '所有渠道';
        searchInputEl.value = filters.search || allLabel;
      }
    } else if (savedFilters) {
      filters.status = savedFilters.status || 'all';
      // 恢复筛选与交互选择使用相同的认证类型选项。
      filters.authType = getChannelAuthTypeOptions().some(option => option.value === savedFilters.authType) ? savedFilters.authType : 'all';
      filters.model = savedFilters.model || 'all';
      filters.modelExact = filters.model !== 'all' && savedFilters.modelExact !== false;
      filters.search = savedFilters.search || '';
      filters.searchExact = savedFilters.searchExact === true;
      document.getElementById('statusFilter').value = filters.status;
      if (typeof channelAuthTypeFilterCombobox !== 'undefined' && channelAuthTypeFilterCombobox) {
        channelAuthTypeFilterCombobox.setValue(filters.authType, channelAuthTypeFilterLabel(filters.authType));
      } else {
        const authTypeFilterEl = document.getElementById('channelAuthTypeFilter');
        if (authTypeFilterEl) authTypeFilterEl.value = channelAuthTypeFilterLabel(filters.authType);
      }
      if (typeof modelFilterCombobox !== 'undefined' && modelFilterCombobox) {
        modelFilterCombobox.setValue(filters.model, modelFilterInputValueFromFilterValue(filters.model));
      } else {
        const modelFilterEl = document.getElementById('modelFilter');
        if (modelFilterEl) modelFilterEl.value = modelFilterInputValueFromFilterValue(filters.model);
      }
      if (typeof channelNameCombobox !== 'undefined' && channelNameCombobox) {
        const allLabel = (typeof getChannelNameAllLabel === 'function')
          ? getChannelNameAllLabel()
          : ((window.t && window.t('channels.channelNameAll')) || '所有渠道');
        channelNameCombobox.setValue(filters.search, filters.search || allLabel);
      } else {
        const searchInputEl = document.getElementById('searchInput');
        if (searchInputEl) {
          const allLabel = (window.t && window.t('channels.channelNameAll')) || '所有渠道';
          searchInputEl.value = filters.search || allLabel;
        }
      }
      saveChannelsFilters();
    }

    // 并行化第二批：筛选选项、渠道列表与统计互不依赖
    await Promise.all([
      loadChannelsFilterOptions(),
      loadChannels(),
      loadChannelStats()
    ]);
    highlightFromHash();
    window.addEventListener('hashchange', highlightFromHash);

    window.i18n.onLocaleChange(() => {
      renderChannels();
      updateChannelAuthTypeOptions();
      updateModelOptions();
      updateChannelsPagination();
      if (typeof syncChannelSaveButtonLabel === 'function') syncChannelSaveButtonLabel();
    });

    // 自动刷新（system_settings.auto_refresh_interval_seconds，0=禁用）
    // 通过 .modal.show 检测跳过编辑/批量/排序等对话框打开期间的刷新，避免丢失未保存内容
    if (typeof window.createAutoRefresh === 'function') {
      window.createAutoRefresh({
        load: () => Promise.all([
          loadChannels(),
          loadChannelStats()
        ])
      }).init();
    }
  }
});

// 批量「高级」面板：Esc 与点击面板外区域关闭（原生 details 只能靠再次点击 summary 收起）
function closeBatchAdvancedOptions(restoreFocus) {
  const advancedOptions = document.getElementById('batchAdvancedOptions');
  if (!advancedOptions || !advancedOptions.open) return false;
  advancedOptions.open = false;
  if (restoreFocus) advancedOptions.querySelector('summary')?.focus();
  return true;
}

document.addEventListener('pointerdown', (e) => {
  if (e.target?.closest?.('#batchAdvancedOptions')) return;
  closeBatchAdvancedOptions(false);
});

document.addEventListener('keydown', (e) => {
  // 原生 <dialog>（如 showConfirm）自行处理 Esc，避免冒泡后再关闭底层模态框
  if (e.key === 'Escape' && !e.target?.closest?.('dialog[open]')) {
    const modelImportModal = document.getElementById('modelImportModal');
    const keyImportModal = document.getElementById('keyImportModal');
    const keyExportModal = document.getElementById('keyExportModal');
    const sortModal = document.getElementById('sortModal');
    const deleteModal = document.getElementById('deleteModal');
    const testModal = document.getElementById('testModal');
    const channelModal = document.getElementById('channelModal');

    if (modelImportModal && modelImportModal.classList.contains('show')) {
      closeModelImportModal();
    } else if (keyImportModal && keyImportModal.classList.contains('show')) {
      closeKeyImportModal();
    } else if (keyExportModal && keyExportModal.classList.contains('show')) {
      closeKeyExportModal();
    } else if (sortModal && sortModal.classList.contains('show')) {
      closeSortModal();
    } else if (deleteModal && deleteModal.classList.contains('show')) {
      closeDeleteModal();
    } else if (testModal && testModal.classList.contains('show')) {
      closeTestModal();
    } else if (channelModal && channelModal.classList.contains('show')) {
      closeModal();
    } else {
      // 无模态框打开时 Esc 才收起高级面板，避免抢走模态框的关闭语义
      closeBatchAdvancedOptions(true);
    }
  }
});

window.addEventListener('pageshow', async (event) => {
  const urlChannelId = new URLSearchParams(location.search).get('id');
  if (!event.persisted || urlChannelId) return;

  await Promise.all([
    loadChannelsFilterOptions(),
    loadChannels()
  ]);
});
