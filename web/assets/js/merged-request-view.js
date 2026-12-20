/**
 * Debug 请求合并视图：把 Claude Messages、OpenAI Chat/Responses、Gemini、System One 请求体
 * 解析为按角色排列的对话，省略工具 schema、客户端元数据等调试时很少关心的字段。
 */
(function () {
  'use strict';

  const META_FIELDS = [
    ['model', body => body.model],
    ['stream', body => body.stream],
    ['reasoning', body => body.reasoning?.effort ?? body.reasoning_effort ?? body.output_config?.effort ??
      body.thinking?.budget_tokens ?? body.thinking?.type ??
      body.generationConfig?.thinkingConfig?.thinkingLevel ?? body.generationConfig?.thinkingConfig?.thinkingBudget],
    ['max_tokens', body => body.max_tokens ?? body.max_output_tokens ?? body.max_completion_tokens ??
      body.generationConfig?.maxOutputTokens],
    ['previous_response_id', body => body.previous_response_id]
  ];

  const CONVERSATION_KEYS = new Set(['input', 'messages', 'contents']);
  const INLINE_IMAGE_URL = /^data:image\/(png|jpeg|gif|webp);base64,/;
  const CODEX_IMAGE_OPEN = /^<image name=(.+?)(?: path="([^"]*)")?>$/;
  const NOTE_MAX_LENGTH = 300;
  const PREVIEW_MAX_LENGTH = 160;
  const CLAMP_MIN_LINES = 15;

  /**
   * @brief 把任意 JSON 值转成可读文本
   * @param value 字符串原样返回，其余值格式化为缩进 JSON
   * @return 可直接展示的文本
   */
  function stringify(value) {
    if (typeof value === 'string') return value;
    if (value === undefined || value === null) return '';
    return JSON.stringify(value, (key, v) => (key === 'encrypted_content' ? '[encrypted]' : v), 2);
  }

  /**
   * @brief 格式化工具参数；JSON 字符串参数展开为缩进 JSON
   * @param value 工具调用参数（对象或 JSON 字符串）
   * @return 可读的参数文本
   */
  function formatArgs(value) {
    if (typeof value !== 'string') return stringify(value);
    try {
      return JSON.stringify(JSON.parse(value), null, 2);
    } catch {
      return value;
    }
  }

  /**
   * @brief 提取内容块中的文本，非文本块以 [type] 占位
   * @param content 字符串、内容块数组或单个对象
   * @return 拼接后的文本
   */
  function contentText(content) {
    if (!Array.isArray(content)) return stringify(content);
    return content.map(block => {
      if (typeof block === 'string') return block;
      if (typeof block?.text === 'string') return block.text;
      return `[${block?.type || 'block'}]`;
    }).join('\n');
  }

  /**
   * @brief 把字节数格式化为 B/KB/MB
   * @param bytes 字节数
   * @return 可读大小文本
   */
  function formatSize(bytes) {
    if (bytes < 1024) return `${bytes} B`;
    if (bytes < 1024 * 1024) return `${Math.round(bytes / 1024)} KB`;
    return `${(bytes / 1024 / 1024).toFixed(1)} MB`;
  }

  /**
   * @brief 把图片地址转换为展示片段
   * @param url 图片地址：data URL、远程链接或缺失
   * @return 仅 PNG/JPEG/GIF/WebP 的 base64 data URL 返回 image 片段，其余返回 media 文字占位
   * @details 远程链接只显示文字，避免查看日志时向第三方发请求；SVG 等可携带脚本的格式不渲染。
   */
  function imagePart(url) {
    if (typeof url !== 'string' || url === '') return { kind: 'media', text: '[image]' };
    const match = INLINE_IMAGE_URL.exec(url);
    if (!match) {
      const comma = url.indexOf(',');
      return { kind: 'media', text: `[image: ${url.startsWith('data:') && comma >= 0 ? url.slice(0, comma) : url}]` };
    }
    const base64Length = url.length - match[0].length;
    const padding = url.endsWith('==') ? 2 : (url.endsWith('=') ? 1 : 0);
    const size = formatSize(Math.floor(base64Length * 3 / 4) - padding);
    return { kind: 'image', src: url, format: match[1].toUpperCase(), size, text: `[image: image/${match[1]} ${size}]` };
  }

  /**
   * @brief 把单个内容块转换为展示片段
   * @param block Claude/OpenAI/Responses 内容块
   * @return 展示片段 {kind, name?, text}
   */
  function blockPart(block) {
    if (typeof block === 'string') return { kind: 'text', text: block };
    switch (block?.type) {
      case 'text':
      case 'input_text':
      case 'output_text':
        return { kind: 'text', text: block.text };
      case 'refusal':
        return { kind: 'text', text: block.refusal };
      case 'thinking':
        return { kind: 'thinking', text: block.thinking };
      case 'redacted_thinking':
        return { kind: 'thinking', text: '' };
      case 'tool_use':
      case 'server_tool_use':
        return { kind: 'tool_call', name: block.name, callId: block.id, text: formatArgs(block.input) };
      case 'tool_result':
        return { kind: 'tool_result', callId: block.tool_use_id, text: contentText(block.content), error: block.is_error === true };
      case 'image_url':
      case 'input_image': {
        const image = block.image_url;
        return imagePart(typeof image === 'string' ? image : image?.url);
      }
      case 'image': {
        const source = block.source;
        return imagePart(source?.type === 'base64' ? `data:${source.media_type};base64,${source.data}` : source?.url);
      }
      default: {
        const mediaType = block?.source?.media_type || block?.mime_type || block?.filename || '';
        return { kind: 'media', text: `[${block?.type || 'block'}${mediaType ? `: ${mediaType}` : ''}]` };
      }
    }
  }

  /**
   * @brief 折叠 Codex 包在图片两侧的 <image name=… path=…> / </image> 文本
   * @param parts 消息片段
   * @return 新片段列表；包装的名称写入图片片段 name，本地路径写入 path
   * @details 这两行是给模型看的标记，原样展示会像残缺的 HTML 并带出很长的本地路径。
   */
  function foldCodexImageWrappers(parts) {
    const folded = [];
    for (let i = 0; i < parts.length; i++) {
      const open = parts[i].kind === 'text' && CODEX_IMAGE_OPEN.exec(parts[i].text);
      const image = parts[i + 1];
      if (open && (image?.kind === 'image' || image?.kind === 'media') && parts[i + 2]?.text === '</image>') {
        folded.push({ ...image, name: open[1], path: open[2], text: `${open[1]} ${image.text}` });
        i += 2;
      } else {
        folded.push(parts[i]);
      }
    }
    return folded;
  }

  /**
   * @brief 解析 Claude Messages / OpenAI Chat 的单条消息
   * @param message 含 role、content 及可选 tool_calls 的消息
   * @return 统一消息结构 {role, parts}
   */
  function chatMessage(message) {
    const role = message.role;
    if (role === 'tool') {
      return { role, parts: [{ kind: 'tool_result', callId: message.tool_call_id, text: contentText(message.content) }] };
    }
    const parts = [];
    const reasoning = message.reasoning_content ?? message.reasoning;
    if (typeof reasoning === 'string' && reasoning) parts.push({ kind: 'thinking', text: reasoning });
    if (Array.isArray(message.content)) {
      parts.push(...foldCodexImageWrappers(message.content.map(blockPart)));
    } else if (message.content !== undefined && message.content !== null) {
      parts.push({ kind: 'text', text: stringify(message.content) });
    }
    for (const call of message.tool_calls || []) {
      parts.push({ kind: 'tool_call', name: call.function?.name, callId: call.id, text: formatArgs(call.function?.arguments) });
    }
    return { role, parts };
  }

  /**
   * @brief 解析 OpenAI Responses 的 input 条目
   * @param item message、function_call、reasoning 等 Responses 条目
   * @return 统一消息结构 {role, parts}
   */
  function responsesItem(item) {
    if (typeof item === 'string') return { role: 'user', parts: [{ kind: 'text', text: item }] };
    switch (item.type) {
      case undefined:
      case 'message':
        return chatMessage(item);
      case 'function_call':
        return { role: 'assistant', parts: [{ kind: 'tool_call', name: item.name, callId: item.call_id, text: formatArgs(item.arguments) }] };
      case 'custom_tool_call':
        return { role: 'assistant', parts: [{ kind: 'tool_call', name: item.name, callId: item.call_id, text: stringify(item.input) }] };
      case 'function_call_output':
      case 'custom_tool_call_output':
        return { role: 'tool', parts: [{ kind: 'tool_result', callId: item.call_id, text: contentText(item.output) }] };
      case 'reasoning': {
        const summary = (item.summary || []).map(s => s.text).filter(Boolean).join('\n\n');
        return { role: 'assistant', parts: [{ kind: 'thinking', text: summary }] };
      }
      default:
        return { role: 'assistant', parts: [{ kind: 'tool_call', name: item.type, text: stringify(item) }] };
    }
  }

  /**
   * @brief 解析 Gemini contents 条目
   * @param content 含 role 与 parts 的 Gemini 内容
   * @return 统一消息结构 {role, parts}；model 角色映射为 assistant
   */
  function geminiContent(content) {
    const role = content.role === 'model' ? 'assistant' : (content.role || 'user');
    const parts = (content.parts || []).map(part => {
      if (typeof part.text === 'string') return { kind: part.thought ? 'thinking' : 'text', text: part.text };
      if (part.functionCall) {
        const call = part.functionCall;
        return { kind: 'tool_call', name: call.name, callId: call.id ?? call.name, text: stringify(call.args) };
      }
      if (part.functionResponse) {
        const response = part.functionResponse;
        return { kind: 'tool_result', callId: response.id ?? response.name, text: stringify(response.response) };
      }
      if (part.inlineData?.mimeType?.startsWith('image/')) {
        return imagePart(`data:${part.inlineData.mimeType};base64,${part.inlineData.data}`);
      }
      const data = part.inlineData || part.fileData;
      if (data) return { kind: 'media', text: `[${data.mimeType || 'file'}]` };
      return { kind: 'tool_call', name: Object.keys(part)[0], text: stringify(part) };
    });
    return { role, parts };
  }

  /**
   * @brief 收集工具定义名称
   * @param tools 各协议的 tools 数组
   * @return 工具名列表；内置工具用 type 或键名代替，Codex namespace 工具展开为 namespace.name
   */
  function toolNames(tools) {
    if (!Array.isArray(tools)) return [];
    return tools.flatMap(tool => {
      const declarations = tool.functionDeclarations || tool.function_declarations;
      if (Array.isArray(declarations)) return declarations.map(d => d.name);
      if (tool.type === 'namespace' && Array.isArray(tool.tools)) return tool.tools.map(sub => `${tool.name}.${sub.name}`);
      return [tool.name || tool.function?.name || tool.type || Object.keys(tool)[0]];
    });
  }

  /**
   * @brief 把工具结果挂到对应的工具调用上，使一次调用的参数与结果在同一处查看
   * @param messages 统一消息列表；会就地移除已配对的结果片段
   * @return 同一列表；找不到调用的结果保持原位
   * @details Gemini 未带 id 时以函数名配对，按出现顺序匹配最近一次同名调用。
   */
  function attachToolResults(messages) {
    const calls = new Map();
    for (const message of messages) {
      message.parts = message.parts.filter(part => {
        if (part.kind === 'tool_call' && part.callId) calls.set(part.callId, part);
        if (part.kind !== 'tool_result') return true;
        const call = calls.get(part.callId);
        if (!call) return true;
        call.result = { text: part.text, error: part.error === true };
        calls.delete(part.callId);
        return false;
      });
    }
    return messages;
  }

  /**
   * @brief 合并相邻同角色的非用户消息，使一轮助手回复（思考 + 文本 + 工具调用）落在同一气泡
   * @param messages 统一消息列表
   * @return 合并后的消息列表，已剔除空片段与空消息（如无摘要的加密推理）；用户消息各自成泡，便于区分每次输入
   */
  function mergeAdjacent(messages) {
    const merged = [];
    for (const message of messages) {
      const parts = message.parts.filter(part => part.result || (part.text !== undefined && part.text !== null && part.text !== ''));
      if (parts.length === 0) continue;
      const last = merged[merged.length - 1];
      if (last && last.role === message.role && message.role !== 'user') {
        last.parts.push(...parts);
      } else {
        merged.push({ role: message.role, parts });
      }
    }
    return merged;
  }

  /**
   * @brief 从被截断的请求体中恢复对话数组里完整的前若干条
   * @param text 无法整体解析的请求体文本
   * @return 补齐括号后的请求体对象；找不到顶层（或 Antigravity request 下的）对话数组时返回 null
   * @details Debug 日志按字节上限截断请求体，截断点常落在大段 base64 图片中。这里按字符串与
   *          括号深度扫描，截到对话数组最后一个完整条目并闭合外层；数组之后的字段丢失。
   */
  function recoverTruncatedBody(text) {
    const stack = [];
    let key;
    let target;
    let end = -1;
    for (let i = 0; i < text.length; i++) {
      const ch = text[i];
      if (ch === '"') {
        let close = i;
        for (;;) {
          close = text.indexOf('"', close + 1);
          if (close < 0) break;
          let slashes = 0;
          while (text[close - 1 - slashes] === '\\') slashes++;
          if (slashes % 2 === 0) break;
        }
        if (close < 0) break;
        const top = stack[stack.length - 1];
        if (top?.expectKey) {
          key = JSON.parse(text.slice(i, close + 1));
          top.expectKey = false;
        } else if (target && stack.length === target.depth) {
          end = close + 1;
        }
        i = close;
      } else if (ch === '{' || ch === '[') {
        const frameKey = stack[stack.length - 1]?.open === '{' ? key : undefined;
        const atConversationPath = stack.length === 1 || (stack.length === 2 && stack[1].key === 'request');
        stack.push({ open: ch, key: frameKey, expectKey: ch === '{' });
        if (!target && ch === '[' && stack[0].open === '{' && atConversationPath && CONVERSATION_KEYS.has(frameKey)) {
          target = { depth: stack.length, start: i + 1, closers: stack.slice(0, -1).reverse().map(f => (f.open === '{' ? '}' : ']')).join('') };
        }
      } else if (ch === '}' || ch === ']') {
        stack.pop();
        if (target && stack.length === target.depth) end = i + 1;
        if (target && stack.length < target.depth) {
          end = i;
          break;
        }
      } else if (ch === ',' && stack[stack.length - 1]?.open === '{') {
        stack[stack.length - 1].expectKey = true;
      }
    }
    if (!target) return null;
    try {
      return JSON.parse(`${text.slice(0, end < 0 ? target.start : end)}]${target.closers}`);
    } catch {
      return null;
    }
  }

  /**
   * @brief 解开动态思考决策的单字段对话包装，保留外部 System One 请求的其他状态数据
   * @param state 原生 state 或 Decisions 的 input
   * @return 对话原文、纯文本或格式化后的结构化状态
   */
  function decisionStateText(state) {
    if (typeof state === 'string' && /^\s*[\[{]/.test(state)) {
      try {
        state = JSON.parse(state);
      } catch {
        return state;
      }
    }
    if (typeof state?.conversation === 'string' && Object.keys(state).length === 1) return state.conversation;
    return stringify(state);
  }

  /**
   * @brief 把请求体解析为对话结构
   * @param bodyText Debug 日志中的原始请求体文本
   * @return {meta, tools, questions, messages, truncatedItems?}；请求体不是 JSON 对象或不含可识别的对话字段时返回 null；
   *         请求体被截断时 truncatedItems 为恢复出的对话条目数
   * @details Gemini 兼容 Antigravity 的 {request: {...}} 包装；顶层 system/instructions
   *          作为首条 system 消息；Codex additional_tools 条目并入工具定义。
   */
  function parseRequestConversation(bodyText) {
    let body;
    let truncated = false;
    try {
      body = JSON.parse(bodyText);
    } catch {
      body = recoverTruncatedBody(bodyText);
      truncated = true;
    }
    if (!body || typeof body !== 'object' || Array.isArray(body)) return null;

    const gemini = Array.isArray(body.contents) ? body : (Array.isArray(body.request?.contents) ? body.request : null);
    const messages = [];
    const questions = [];
    let tools;
    if (gemini) {
      const system = gemini.systemInstruction ?? gemini.system_instruction;
      if (system) messages.push(geminiContent({ ...system, role: 'system' }));
      messages.push(...gemini.contents.map(geminiContent));
      tools = gemini.tools;
    } else if (Array.isArray(body.messages)) {
      if (body.system !== undefined) {
        messages.push({ role: 'system', parts: [{ kind: 'text', text: contentText(body.system) }] });
      }
      messages.push(...body.messages.map(chatMessage));
      tools = body.tools;
    } else if (body.questions && typeof body.questions === 'object' && (body.state != null || typeof body.input === 'string')) {
      if (Array.isArray(body.questions)) {
        for (const question of body.questions) {
          if (typeof question?.name !== 'string') return null;
          const { name, ...definition } = question;
          questions.push({ name, text: stringify(definition) });
        }
      } else {
        for (const [name, definition] of Object.entries(body.questions)) {
          questions.push({ name, text: stringify(definition) });
        }
      }
      if (!questions.length) return null;
      messages.push(responsesItem(decisionStateText(body.state ?? body.input)));
    } else if (body.input !== undefined) {
      if (body.instructions) messages.push({ role: 'system', parts: [{ kind: 'text', text: body.instructions }] });
      const input = Array.isArray(body.input) ? body.input : [body.input];
      tools = Array.isArray(body.tools) ? [...body.tools] : [];
      for (const item of input) {
        if (item?.type === 'additional_tools') tools.push(...(item.tools || []));
        else messages.push(responsesItem(item));
      }
    } else {
      return null;
    }

    const meta = [];
    for (const [key, read] of META_FIELDS) {
      const value = read(body) ?? (gemini ? read(gemini) : undefined);
      if (value !== undefined && value !== null && value !== '') meta.push({ key, value: String(value) });
    }
    const conversation = { meta, tools: toolNames(tools), questions, messages: mergeAdjacent(attachToolResults(messages)) };
    if (truncated) conversation.truncatedItems = (gemini?.contents ?? body.messages ?? body.input).length;
    return conversation;
  }

  /**
   * @brief 生成合并视图的纯文本副本，供复制按钮使用
   * @param conversation parseRequestConversation 的结果
   * @return 按角色分段的文本
   */
  function requestTranscript(conversation) {
    const sections = [];
    if (conversation.truncatedItems !== undefined) sections.push(`truncated: first ${conversation.truncatedItems} items`);
    if (conversation.meta.length) sections.push(conversation.meta.map(m => `${m.key}: ${m.value}`).join('\n'));
    if (conversation.tools.length) sections.push(`tools: ${conversation.tools.join(', ')}`);
    for (const question of conversation.questions) sections.push(`[question ${question.name}]\n${question.text}`);
    for (const message of conversation.messages) {
      const lines = [`[${message.role}]`];
      for (const part of message.parts) {
        lines.push(['text', 'media', 'image'].includes(part.kind) ? part.text : `<${part.kind}${part.name ? ` ${part.name}` : ''}>\n${part.text}`);
        if (part.result) lines.push(`<tool_result${part.result.error ? ' error' : ''}>\n${part.result.text}`);
      }
      sections.push(lines.join('\n'));
    }
    return sections.join('\n\n');
  }

  /**
   * @brief 读取界面文案
   * @param key i18n 键
   * @param fallback i18n 未加载时的中文文案
   * @return 当前语言文案
   */
  function label(key, fallback) {
    if (typeof window.t === 'function') return window.t(key) || fallback;
    return fallback;
  }

  /**
   * @brief 创建带类名和纯文本内容的元素；正文只走 textContent，不解析 HTML
   * @param tag 标签名
   * @param className 类名，可为空
   * @param text 文本内容，undefined 时不设置
   * @return 新元素
   */
  function createElement(tag, className, text) {
    const el = document.createElement(tag);
    if (className) el.className = className;
    if (text !== undefined) el.textContent = text;
    return el;
  }

  /**
   * @brief 创建默认折叠的思考/工具区块，复用聊天气泡的折叠样式
   * @param kind thinking 使用思考样式，其余使用工具调用样式
   * @param summaryText 折叠标题
   * @param contentText 展开后的纯文本内容
   * @return details 元素
   */
  function createDetails(kind, summaryText, contentText) {
    const prefix = kind === 'thinking' ? 'chat-thinking' : 'chat-tool-calls';
    const details = createElement('details', prefix);
    details.append(
      createElement('summary', `${prefix}-summary`, summaryText),
      createElement('div', `${prefix}-content`, contentText)
    );
    return details;
  }

  /**
   * @brief 提取工具参数或输出的单行摘要，显示在折叠标题上
   * @param text 参数或输出文本
   * @return 首个非空行；JSON 对象参数取第一个字符串字段（通常是命令或路径）
   */
  function previewLine(text) {
    let value = text;
    if (text.startsWith('{')) {
      try {
        value = Object.values(JSON.parse(text)).find(v => typeof v === 'string') ?? text;
      } catch {
        // 非 JSON 文本直接取首行
      }
    }
    const line = value.split('\n').find(l => l.trim()) ?? '';
    return line.trim().slice(0, PREVIEW_MAX_LENGTH);
  }

  /**
   * @brief 创建单个工具调用行：标题显示工具名与单行摘要，展开后显示参数与结果
   * @param name 工具名；未配对的孤立结果为"工具结果"
   * @param text 参数文本或孤立结果文本
   * @param result 已配对的结果 {text, error}，可为空
   * @param error 孤立结果自身是否为错误
   * @return details 元素
   */
  function toolRow(name, text, result, error) {
    const summary = createElement('summary', 'debug-request-tool__summary');
    summary.append(createElement('span', 'debug-request-tool__name', name));
    const preview = previewLine(text);
    if (preview) summary.append(createElement('span', 'debug-request-preview', preview));
    if (error || result?.error) summary.append(createElement('span', 'debug-request-tool__error', 'error'));
    const body = createElement('div', 'debug-request-tool__body');
    body.append(createElement('pre', 'debug-request-code', text));
    if (result) {
      body.append(
        createElement('div', 'debug-request-section', label('logs.debugToolResult', '工具结果')),
        createElement('pre', 'debug-request-code', result.text)
      );
    }
    const details = createElement('details', 'debug-request-tool');
    details.append(summary, body);
    return details;
  }

  /**
   * @brief 渲染图片缩略图，点击在缩略图与原尺寸之间切换
   * @param part image 片段，src 已限定为位图 data URL
   * @return figure 元素
   * @note 不用链接打开原图：浏览器禁止顶层导航到 data URL。
   */
  function imageElement(part) {
    const figure = createElement('figure', 'debug-request-image');
    const img = createElement('img');
    img.loading = 'lazy';
    img.decoding = 'async';
    img.alt = part.text;
    if (part.path) img.title = part.path;
    img.src = part.src;
    img.addEventListener('click', () => img.classList.toggle('is-expanded'));
    figure.append(img, createElement('figcaption', '', [part.name, part.format, part.size].filter(Boolean).join(' · ')));
    return figure;
  }

  /**
   * @brief 渲染一条消息的全部片段
   * @param role 消息角色
   * @param parts 消息片段
   * @return 元素列表：相邻的文本/图片/媒体合成一个正文气泡，相邻的工具调用合成一个工具列表，
   *         system/developer 文本与思考折叠显示
   */
  function messageElements(role, parts) {
    const nodes = [];
    let content = null;
    let tools = null;
    for (const part of parts) {
      const isTool = part.kind === 'tool_call' || part.kind === 'tool_result';
      const inline = part.kind === 'image' || part.kind === 'media' ||
        (part.kind === 'text' && role !== 'system' && role !== 'developer');
      if (!isTool) tools = null;
      if (!inline) content = null;
      if (isTool) {
        if (!tools) {
          tools = createElement('div', 'chat-tool-calls debug-request-tools');
          nodes.push(tools);
        }
        tools.append(part.kind === 'tool_call'
          ? toolRow(part.name, part.text, part.result, false)
          : toolRow(label('logs.debugToolResult', '工具结果'), part.text, null, part.error));
      } else if (inline) {
        if (!content) {
          content = createElement('div', 'chat-message-content');
          content._lines = 0;
          nodes.push(content);
        }
        content.append(inlineElement(role, part));
        content._lines += part.text.split('\n').length;
      } else {
        const title = part.kind === 'thinking'
          ? label('modelTest.chat.thinking', '思考')
          : label('logs.debugSystemPrompt', '系统提示词');
        nodes.push(createDetails('thinking', title, part.text));
      }
    }
    return nodes.flatMap(node => (node.classList.contains('chat-message-content') ? clampLongContent(node) : [node]));
  }

  /**
   * @brief 渲染正文气泡内的单个片段
   * @param role 消息角色；助手文本按 Markdown 渲染，用户文本保留原样换行
   * @param part 文本、图片或媒体占位片段
   * @return 片段元素
   */
  function inlineElement(role, part) {
    if (part.kind === 'image') return imageElement(part);
    const el = createElement('div', 'debug-request-text');
    if (part.kind === 'text' && role !== 'user' && window.MarkdownRenderer) {
      el.classList.add('debug-request-text--markdown');
      window.MarkdownRenderer.render(el, part.text);
    } else {
      el.textContent = part.text;
    }
    return el;
  }

  /**
   * @brief 长正文默认收起，避免一条长消息占满屏幕、看不出问答节奏
   * @param content 正文气泡元素，_lines 为其源文本行数
   * @return 正文气泡；超过 CLAMP_MIN_LINES 行时追加展开/收起按钮
   */
  function clampLongContent(content) {
    if (content._lines <= CLAMP_MIN_LINES) return [content];
    const expandText = label('logs.debugExpandMessage', '展开全文');
    const collapseText = label('logs.debugCollapseMessage', '收起');
    content.classList.add('is-clamped');
    const toggle = createElement('button', 'debug-request-expand', expandText);
    toggle.type = 'button';
    toggle.addEventListener('click', () => {
      const clamped = content.classList.toggle('is-clamped');
      toggle.textContent = clamped ? expandText : collapseText;
    });
    return [content, toggle];
  }

  /**
   * @brief 在容器中渲染请求合并视图
   * @param target 容器元素或其 id
   * @param bodyText 原始请求体文本
   * @note 覆盖容器内容并设置 _rawText 供复制；无法解析时显示提示文本
   */
  function render(target, bodyText) {
    const el = typeof target === 'string' ? document.getElementById(target) : target;
    const conversation = parseRequestConversation(bodyText);
    if (!conversation) {
      el.replaceChildren(createElement('div', 'debug-request-meta', label('logs.debugMergeRequestUnsupported', '请求体不是可识别的对话 JSON')));
      el._rawText = '';
      return;
    }

    const nodes = [];
    if (conversation.truncatedItems !== undefined) {
      const count = conversation.truncatedItems;
      const notice = typeof window.t === 'function'
        ? window.t('logs.debugRequestTruncated', { count })
        : `请求体已截断，仅显示前 ${count} 条`;
      nodes.push(createElement('div', 'debug-request-notice', notice));
    }
    if (conversation.meta.length || conversation.tools.length) {
      const meta = createElement('div', 'debug-request-meta');
      for (const item of conversation.meta) {
        meta.append(createElement('span', 'debug-request-meta__item', `${item.key}: ${item.value}`));
      }
      nodes.push(meta);
      if (conversation.tools.length) {
        nodes.push(createDetails('tool_call', `${label('logs.debugToolDefinitions', '工具定义')} (${conversation.tools.length})`,
          conversation.tools.join(', ')));
      }
    }
    for (const question of conversation.questions) {
      nodes.push(createDetails('tool_call', `${label('logs.debugDecisionQuestion', '决策题目')} · ${question.name}`, question.text));
    }
    for (const message of conversation.messages) {
      const note = (message.role === 'system' || message.role === 'developer') && message.parts.every(part => part.kind === 'text')
        ? message.parts.map(part => part.text.trim()).join('\n')
        : '';
      if (note && note.length <= NOTE_MAX_LENGTH) {
        nodes.push(createElement('div', 'debug-request-note', `${message.role} · ${note}`));
        continue;
      }
      const side = message.role === 'user' ? 'user' : 'assistant';
      const bubble = createElement('div', `chat-message chat-message--${side}`);
      bubble.append(...messageElements(message.role, message.parts));
      nodes.push(bubble);
    }
    el.replaceChildren(...nodes);
    window.highlightPrivacyPlaceholders?.(el);
    el._rawText = requestTranscript(conversation);
  }

  if (typeof window !== 'undefined') {
    window.MergedRequestView = { render };
  }
  if (typeof module !== 'undefined' && module.exports) {
    module.exports = { parseRequestConversation, requestTranscript };
  }
})();
