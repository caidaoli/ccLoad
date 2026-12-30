// 流量统计页与首页摘要共用：方向合计与实时轮询
(function () {
  /**
   * @brief 实时数据轮询间隔（毫秒）
   */
  const POLL_INTERVAL_MS = 3000;

  /**
   * @brief 入站合计：方向以 ccLoad 为参照，取两侧接收量
   * @param bytes 四向字节数
   * @return 客户端与上游接收字节数之和
   */
  const trafficInBytes = (bytes) => bytes.client_in + bytes.upstream_in;
  /**
   * @brief 出站合计：取两侧发送量
   * @param bytes 四向字节数
   * @return 客户端与上游发送字节数之和
   */
  const trafficOutBytes = (bytes) => bytes.client_out + bytes.upstream_out;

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

  /**
   * @brief 浏览器全局与 node:test 共用的导出集合
   */
  const api = { trafficInBytes, trafficOutBytes, startTrafficPolling };
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
  if (typeof window !== 'undefined') Object.assign(window, api);
})();
