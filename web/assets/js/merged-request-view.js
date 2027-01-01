/**
 * Debug 日志合并视图。响应由后端合并后按同一版式渲染；请求在前端把 Claude Messages、OpenAI Chat/Responses、Gemini、System One 请求体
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
  /**
   * @brief OMP 把图片元信息放在用户正文开头，实际图片紧跟该文本块。
   */
  const OMP_IMAGE = /^<IMG id="(\d+)"(?: size="(\d+x\d+)")?(?: path="([^"]*)")?\s*\/>[ \t]*/;
  /**
   * @brief 客户端注入的独立消息块，IRC 发送方属性随折叠标题显示。
   */
  const CLIENT_NOTE = /^<(system-reminder|system-injection|irc)([ \t]+[^>\r\n]*)?>([\s\S]*?)<\/\1>[ \t]*$/gm;
  const NOTE_MAX_LENGTH = 300;
  const PREVIEW_MAX_LENGTH = 300;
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
   * @brief 解析参数或压缩载荷，保留非安全整数的数字原文
   * @param text 可能是 JSON 的文本
   * @return 解析结果，非 JSON 返回 undefined
   */
  function parseArgs(text) {
    try {
      return JSON.parse(text, (_, item, context) =>
        typeof item === 'number' && !Number.isSafeInteger(item) ? JSON.rawJSON(context.source) : item);
    } catch {
      return undefined;
    }
  }

  /**
   * @brief 格式化工具参数或压缩载荷，保留 JSON 中超出安全整数范围的数字原文
   * @param value 工具调用参数（对象或 JSON 字符串）
   * @return 可读的参数文本
   */
  function formatArgs(value) {
    if (typeof value !== 'string') return stringify(value);
    const parsed = parseArgs(value);
    return parsed === undefined ? value : JSON.stringify(parsed, null, 2);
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
   * @brief 将 Codex 图片包装和 OMP 正文前的图片标记合并到相邻图片
   * @param parts 消息片段
   * @return 新片段列表；包装的名称写入图片片段 name，本地路径写入 path
   */
  function foldImageWrappers(parts) {
    const folded = [];
    for (let i = 0; i < parts.length; i++) {
      const part = parts[i];
      const image = parts[i + 1];
      if (part.kind !== 'text' || (image?.kind !== 'image' && image?.kind !== 'media')) {
        folded.push(part);
        continue;
      }
      const open = CODEX_IMAGE_OPEN.exec(part.text);
      if (open && parts[i + 2]?.text === '</image>') {
        folded.push({ ...image, name: open[1], path: open[2], text: `${open[1]} ${image.text}` });
        i += 2;
        continue;
      }
      const marker = image.kind === 'image' && OMP_IMAGE.exec(part.text);
      if (!marker) {
        folded.push(part);
        continue;
      }
      const name = `[Image #${marker[1]}]`;
      folded.push({ ...image, name, dimensions: marker[2], path: marker[3], text: `${name} ${image.text}` });
      const text = part.text.slice(marker[0].length);
      if (text) folded.push({ kind: 'text', text });
      i++;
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
      parts.push(...foldImageWrappers(message.content.map(blockPart)));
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
   * @brief 渲染工具源码，未识别语言时仍以纯文本显示。
   * @param node 目标元素
   * @param text 原始文本
   * @param language 高亮语言
   */
  function appendSource(node, text, language) {
    if (!window.MarkdownRenderer.appendHighlightedCode(node, text, language)) node.append(document.createTextNode(text));
  }

  /**
   * @brief 按 read 路径或检索结果中的分段文件名高亮，保留行号和命中标记。
   * @param text 工具输出，增量请求中可能只有输出没有调用
   * @param path 工具参数中的路径，可带行号范围
   * @return 保留原文的代码块
   */
  function toolOutput(text, path) {
    const pre = createElement('pre', 'debug-request-code');
    const languageFor = window.MarkdownRenderer.codeLanguageFromFilePath;
    let language = languageFor(path?.replace(/:[\d,:-]+$/, ''));
    let start = 0;
    for (const match of text.matchAll(/^(?:#+ ([^\r\n]+)|\[([^\]\r\n]+)\])\r?\n(?=[ *]*\d+(?:-\d+)?[:|])/gm)) {
      if (match.index > start) appendSource(pre, text.slice(start, match.index), language);
      pre.append(createElement('span', 'hljs-section', match[0]));
      language = languageFor((match[1] || match[2]).replace(/#[\da-f]+$/i, ''));
      start = match.index + match[0].length;
    }
    appendSource(pre, text.slice(start), language);
    return pre;
  }

  /**
   * @brief 展开脚本与编辑内容，其他参数继续按 JSON 展示。
   * @param body 折叠行正文
   * @param name 工具名
   * @param text 格式化参数原文
   * @param args 当前折叠行解析出的参数，已单独展示的脚本字段会移除
   * @param result 配对的工具结果，可能缺失
   */
  function renderToolCall(body, name, text, args, result) {
    const path = typeof args?.path === 'string' ? args.path : undefined;
    const language = window.MarkdownRenderer.codeLanguageFromFilePath(path);
    const languages = { command: 'bash', cmd: 'bash', code: args?.language, old_string: language, new_string: language };
    let extracted = false;
    for (const [key, lang] of Object.entries(languages)) {
      if (typeof args?.[key] !== 'string' || typeof lang !== 'string' || !lang) continue;
      const pre = createElement('pre', 'debug-request-code');
      appendSource(pre, args[key], lang);
      body.append(createElement('div', 'debug-request-section', key), pre);
      delete args[key];
      extracted = true;
    }
    if (extracted) text = Object.keys(args).length ? JSON.stringify(args, null, 2) : '';
    if (text) {
      const pre = createElement('pre', 'debug-request-code');
      appendSource(pre, text, args ? 'json' : name === 'apply_patch' ? 'diff' : '');
      body.append(pre);
    }
    if (result) {
      body.append(createElement('div', 'debug-request-section', label('logs.debugToolResult', '工具结果')),
        toolOutput(result.text, path));
    }
  }

  /**
   * @brief 创建默认折叠的单行条目：标题显示名称与单行摘要，展开后显示全文
   * @param name 工具名或条目名称
   * @param text 参数、结果或正文文本
   * @param options.kind 工具调用与结果仅在首次展开时高亮
   * @param options.result 已配对的工具结果 {text, error}，可为空
   * @param options.error 条目自身是否为错误结果
   * @return details 元素
   */
  function foldRow(name, text, { kind, result, error = false } = {}) {
    const tool = kind === 'tool_call';
    const summary = createElement('summary', 'debug-request-row__summary');
    summary.append(createElement('span', `debug-request-row__name${tool ? ' debug-request-row__name--tool' : ''}`, name));
    if (error || result?.error) summary.append(createElement('span', 'debug-request-row__error', 'error'));
    const args = text.startsWith('{') ? parseArgs(text) : undefined;
    const command = tool && [args?.command, args?.cmd].find(v => typeof v === 'string');
    const value = command || Object.values(args || {}).find(v => typeof v === 'string') || text;
    const preview = (value.split('\n').find(l => l.trim()) || '').trim().slice(0, PREVIEW_MAX_LENGTH);
    if (preview) {
      const snippet = createElement('span', 'debug-request-row__preview');
      if (command) appendSource(snippet, preview, 'bash');
      else snippet.textContent = preview;
      summary.append(snippet);
    }
    const body = createElement('div', 'debug-request-row__body');
    body.append(createElement('pre', 'debug-request-code', text));
    if (result) body.append(createElement('pre', 'debug-request-code', result.text));
    const details = createElement('details', 'debug-request-row');
    if (tool || kind === 'tool_result') {
      // 折叠时保留可搜索的原文，避免一次高亮整份日志中的所有文件。
      details.addEventListener('toggle', () => {
        body.replaceChildren();
        if (tool) renderToolCall(body, name, text, args, result);
        else body.append(toolOutput(text));
        window.highlightPrivacyPlaceholders?.(body);
      }, { once: true });
    }
    details.append(summary, body);
    return details;
  }

  /**
   * @brief 创建一轮记录：左侧为角色，右侧为内容
   * @param role 协议中的角色名，或请求参数区的标题
   * @param nodes 内容元素
   * @return 一轮记录元素；内容沿用聊天消息类名以复用 Markdown 与代码块样式
   */
  function turnElement(role, nodes) {
    const turn = createElement('section', `debug-request-turn debug-request-turn--${role}`);
    const body = createElement('div', 'chat-message chat-message--assistant debug-request-turn__body');
    body.append(...nodes);
    turn.append(createElement('div', 'debug-request-turn__role', role), body);
    return turn;
  }

  /**
   * @brief 将用户文本中的客户端提示和 IRC 消息分开折叠，保留前后正文
   * @param part 用户消息的文本片段
   * @return 按原顺序排列的 text 与 note 片段，已剔除空白文本
   */
  function splitClientNotes(part) {
    const parts = [];
    let last = 0;
    for (const match of part.text.matchAll(CLIENT_NOTE)) {
      parts.push({ kind: 'text', text: part.text.slice(last, match.index).trim() },
        { kind: 'note', name: match[1] + (match[2] || ''), text: match[3].trim() });
      last = match.index + match[0].length;
    }
    if (last === 0) return [part];
    parts.push({ kind: 'text', text: part.text.slice(last).trim() });
    return parts.filter(p => p.text);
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
    figure.append(img, createElement('figcaption', '', [part.name, part.dimensions, part.format, part.size].filter(Boolean).join(' · ')));
    return figure;
  }

  /**
   * @brief 渲染一条消息的全部片段
   * @param role 消息角色
   * @param parts 消息片段
   * @return 元素列表：相邻的文本/图片/媒体合成一段正文，其余片段各占一个折叠行；
   *         较短的 system/developer 文本直接显示
   */
  function messageElements(role, parts) {
    const nodes = [];
    const isSystem = role === 'system' || role === 'developer';
    let content = null;
    for (const part of role === 'user' ? parts.flatMap(p => (p.kind === 'text' ? splitClientNotes(p) : [p])) : parts) {
      const inline = part.kind === 'image' || part.kind === 'media' ||
        (part.kind === 'text' && !(isSystem && part.text.length > NOTE_MAX_LENGTH));
      if (inline) {
        if (!content) {
          content = createElement('div', 'chat-message-content');
          content._lines = 0;
          nodes.push(content);
        }
        content.append(inlineElement(role, part));
        content._lines += part.text.split('\n').length;
        continue;
      }
      content = null;
      nodes.push(rowElement(part));
    }
    return nodes.flatMap(node => (node.classList.contains('chat-message-content') ? clampLongContent(node) : [node]));
  }

  /**
   * @brief 渲染需要折叠的片段
   * @param part 工具调用、孤立工具结果、思考、客户端提示或较长的系统提示词
   * @return details 元素
   */
  function rowElement(part) {
    switch (part.kind) {
      case 'tool_call':
        return foldRow(part.name, part.text, part);
      case 'tool_result':
        return foldRow(label('logs.debugToolResult', '工具结果'), part.text, part);
      case 'thinking':
        return foldRow(label('modelTest.chat.thinking', '思考'), part.text);
      case 'note':
        return foldRow(part.name, part.text);
      default:
        return foldRow(label('logs.debugSystemPrompt', '系统提示词'), part.text);
    }
  }

  /**
   * @brief 渲染正文内的单个片段
   * @param role 消息角色；助手文本按 Markdown 渲染，其余保留原样换行
   * @param part 文本、图片或媒体占位片段
   * @return 片段元素
   */
  function inlineElement(role, part) {
    if (part.kind === 'image') return imageElement(part);
    const el = createElement('div', 'debug-request-text');
    if (part.kind === 'text' && role === 'assistant' && window.MarkdownRenderer) {
      el.classList.add('debug-request-text--markdown');
      window.MarkdownRenderer.render(el, part.text);
    } else {
      el.textContent = part.text;
    }
    return el;
  }

  /**
   * @brief 长正文默认收起，避免一条长消息占满屏幕、看不出问答节奏
   * @param content 正文元素，_lines 为其源文本行数
   * @return 正文元素；超过 CLAMP_MIN_LINES 行时追加展开/收起按钮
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
      el.replaceChildren(createElement('div', 'debug-request-notice', label('logs.debugMergeRequestUnsupported', '请求体不是可识别的对话 JSON')));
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
    const setup = [];
    if (conversation.meta.length) {
      const meta = createElement('dl', 'debug-request-meta');
      for (const item of conversation.meta) {
        const pair = createElement('div');
        pair.append(createElement('dt', '', item.key), createElement('dd', '', item.value));
        meta.append(pair);
      }
      setup.push(meta);
    }
    if (conversation.tools.length) {
      setup.push(foldRow(`${label('logs.debugToolDefinitions', '工具定义')} (${conversation.tools.length})`, conversation.tools.join(', ')));
    }
    for (const question of conversation.questions) {
      setup.push(foldRow(`${label('logs.debugDecisionQuestion', '决策题目')} · ${question.name}`, question.text));
    }
    if (setup.length) nodes.push(turnElement('request', setup));
    for (const message of conversation.messages) {
      nodes.push(turnElement(message.role, messageElements(message.role, message.parts)));
    }
    el.replaceChildren(...nodes);
    window.highlightPrivacyPlaceholders?.(el);
    el._rawText = requestTranscript(conversation);
  }

  /**
   * @brief 将压缩载荷缩进为 Markdown 代码块，避免标签和反斜杠被当作 Markdown 语法
   * @param content 合并正文，流式刷新时可能尚未收到闭标签
   * @return 仅用于显示的 Markdown，普通回复原样返回
   */
  function responseMarkdown(content) {
    const open = '<condensed_payload>';
    const close = '</condensed_payload>';
    if (!content.includes(open)) return content;
    const separator = '\n\n---\n\n';
    return content.split(separator).map(message => {
      if (!message.startsWith(open)) return message;
      const end = message.lastIndexOf(close);
      if (end < 0) return message.replace(/^/gm, '    ');
      const payload = formatArgs(message.slice(open.length, end));
      const block = `${open}\n${payload}\n${close}`.replace(/^/gm, '    ');
      const rest = message.slice(end + close.length);
      return rest ? `${block}\n\n${rest}` : block;
    }).join(separator);
  }

  /**
   * @brief 在容器中渲染响应合并视图：思考折叠成一行，正文与工具调用直接显示
   * @param el 容器元素
   * @param response 后端合并结果 {reasoning, content, tools}，正文与工具调用为 Markdown；各字段可缺省
   * @note 覆盖容器内容并设置 _rawText 供复制；重绘时保留思考的展开状态
   */
  function renderResponse(el, { reasoning = '', content = '', tools = '' }) {
    const nodes = [];
    if (reasoning) {
      const thinking = foldRow(label('modelTest.chat.thinking', '思考'), reasoning);
      thinking.open = el.querySelector('.debug-request-row')?.open === true;
      nodes.push(thinking);
    }
    const sections = [[responseMarkdown(content), 'chat-message-content'], [tools, 'chat-message-content debug-response-tools']]
      .filter(([markdown]) => markdown)
      .map(([markdown, className]) => ({ markdown, node: createElement('div', className) }));
    nodes.push(...sections.map(section => section.node));
    el.replaceChildren(...(nodes.length ? [turnElement('assistant', nodes)] : []));
    for (const { node, markdown } of sections) window.MarkdownRenderer.render(node, markdown);
    window.highlightPrivacyPlaceholders?.(el);
    el._rawText = [reasoning, content, tools].filter(Boolean).join('\n\n');
  }

  if (typeof window !== 'undefined') {
    window.MergedRequestView = { render, renderResponse };
  }
  if (typeof module !== 'undefined' && module.exports) {
    module.exports = { parseRequestConversation, requestTranscript };
  }
})();
