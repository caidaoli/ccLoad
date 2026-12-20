(function () {
  'use strict';

  const MERGE_ENDPOINT = '/admin/debug-logs/merged-response';

  async function gzipBytes(bytes) {
    if (typeof CompressionStream !== 'function') return null;
    const stream = new Blob([bytes]).stream().pipeThrough(new CompressionStream('gzip'));
    const compressed = await new Response(stream).arrayBuffer();
    return new Uint8Array(compressed);
  }

  async function buildMergeRequestBody(respBody) {
    const json = JSON.stringify({ resp_body: String(respBody || '') });
    const bytes = new TextEncoder().encode(json);
    try {
      const gzipped = await gzipBytes(bytes);
      if (gzipped && gzipped.byteLength > 0 && gzipped.byteLength < bytes.byteLength) {
        return {
          body: gzipped,
          headers: {
            'Content-Type': 'application/json',
            'Content-Encoding': 'gzip',
          },
        };
      }
    } catch (_) {
      // Fall through to plain JSON. Compression is an optimization, not a contract.
    }
    return {
      body: json,
      headers: { 'Content-Type': 'application/json' },
    };
  }

  async function mergeUpstreamResponse(respBody) {
    const request = await buildMergeRequestBody(respBody);
    const payload = await fetchAPIWithAuth(MERGE_ENDPOINT, {
      method: 'POST',
      headers: request.headers,
      body: request.body,
    });
    if (!payload.success) {
      throw new Error(payload.error || 'merge response failed');
    }
    return payload.data || { reasoning: '', content: '', tools: '' };
  }

  /**
   * @brief 让服务端按调试日志地址读取并合并响应，避免回传弹窗中已有的正文
   * @param debugLogUrl 调试日志详情接口地址（历史日志或运行中请求）
   * @param translated 是否合并转换后响应
   * @param respBody 当前弹窗中的响应正文；服务端已不再持有该日志时上传它合并
   * @return 合并结果 {reasoning, content, tools}
   * @throw Error 合并失败
   */
  async function mergeDebugLogResponse(debugLogUrl, translated, respBody) {
    const { res, payload } = await fetchAPIWithAuthRaw(
      `${debugLogUrl}/merged-response${translated ? '?translated=1' : ''}`
    );
    if (payload.success) return payload.data;
    // 运行中请求已结束或历史日志已过保留期时，服务端不再持有正文
    if (res.status === 404) return mergeUpstreamResponse(respBody);
    throw new Error(payload.error || 'merge response failed');
  }

  window.MergedResponseClient = {
    mergeUpstreamResponse,
    mergeDebugLogResponse,
  };
})();
