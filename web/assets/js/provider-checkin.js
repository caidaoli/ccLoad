/* 签到结果仅在明确成功或已完成时计为成功；接口消息始终由调用方作为纯文本展示。 */
(function (root) {
  const codeBuddyStatuses = {
    success: 'checkinSuccess',
    already_checked: 'alreadyCheckedIn',
    inactive: 'checkinInactive',
    ineligible: 'checkinIneligible',
    unknown: 'checkinUnknown',
    failed: 'checkinFailed'
  };
  const qoderStatuses = ['claimed', 'already_claimed', 'unavailable', 'missing_component'];

  function isCodeBuddyCheckinStatus(status) {
    return Object.hasOwn(codeBuddyStatuses, status);
  }

  function codeBuddyCheckinCompleted(status) {
    return status === 'success' || status === 'already_checked';
  }

  function formatProviderCheckin(profile, result, t) {
    const { status, reward, streak, message, unit, balance } = result;
    let statusText;
    switch (profile) {
      case 'codebuddy':
        statusText = t(`channels.codebuddy.${isCodeBuddyCheckinStatus(status) ? codeBuddyStatuses[status] : 'checkinUnknown'}`);
        break;
      case 'qoder':
        statusText = t(`channels.qoder.${qoderStatuses.includes(status) ? status : 'checkinFailed'}`);
        break;
      default:
        return '';
    }
    const parts = [statusText];
    if (Number.isFinite(reward)) {
      parts.push(t('channels.management.reward', { amount: unit ? `${reward} ${unit}` : reward }));
    }
    if (Number.isFinite(streak)) parts.push(t('channels.codebuddy.checkinStreak', { days: streak }));
    if (Number.isFinite(balance?.remaining)) {
      parts.push(t('logs.checkinBalance', { amount: balance.unit ? `${balance.remaining} ${balance.unit}` : balance.remaining }));
    }
    const detail = typeof message === 'string' ? message.trim() : '';
    if (detail) parts.push(detail);
    return parts.join(' · ');
  }

  const api = { isCodeBuddyCheckinStatus, codeBuddyCheckinCompleted, formatProviderCheckin };
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
  else root.ProviderCheckin = api;
})(typeof window !== 'undefined' ? window : globalThis);
