package app

import (
	"fmt"
	"strings"

	"github.com/MoeForge/moego/ojson"
)

/**
 * @brief 为 ChatGPT Codex 后端改写 Responses 消息中的内嵌音频。
 * @param body 已完成协议转换的 Responses 请求体。
 * @return 音频以同级 audio_url 发送，保留消息和媒体顺序。没有可改写的音频时返回原请求体。
 */
func normalizeCodexInputAudio(body []byte) []byte {
	doc := ojson.NewDoc(body)
	input := doc.Get("input")
	if !input.IsArray() {
		return body
	}

	changed := false
	for itemIndex, item := range input.Array() {
		content := item.Get("content")
		if !content.IsArray() {
			continue
		}
		for partIndex, part := range content.Array() {
			if part.Get("type").Str != "input_audio" || strings.TrimSpace(part.Get("audio_url").Str) != "" {
				continue
			}
			audio := part.Get("input_audio")
			data := firstNonEmpty(audio.Get("data").Str, part.Get("data").Str)
			if data == "" {
				continue
			}
			format := firstNonEmpty(audio.Get("format").Str, audio.Get("mime_type").Str, part.Get("format").Str, part.Get("mime_type").Str)
			rewritten, _ := ojson.SetBytes([]byte(`{"type":"input_audio","audio_url":""}`), "audio_url", codexInputAudioDataURL(data, format))
			if err := doc.SetRawBytes(fmt.Sprintf("input.%d.content.%d", itemIndex, partIndex), rewritten); err == nil {
				changed = true
			}
		}
	}
	if !changed {
		return body
	}
	return doc.Bytes()
}

/**
 * @brief 将未封装的音频数据转为 Codex 后端接受的媒体 URL。
 * @param data 非空的原始 base64 音频或已封装的数据 URL。
 * @param format 音频格式简称或 MIME 类型。缺省沿用 WAV。
 * @return 保留原有数据 URL 或用对应音频 MIME 类型封装的 URL。
 */
func codexInputAudioDataURL(data, format string) string {
	const scheme = "data:"
	if len(data) >= len(scheme) && strings.EqualFold(data[:len(scheme)], scheme) {
		return data
	}
	format = strings.ToLower(format)
	switch format {
	case "":
		format = "wav"
	case "mp3":
		format = "mpeg"
	case "m4a":
		format = "mp4"
	case "pcm16":
		format = "pcm"
	case "g711_ulaw", "g711_alaw":
		format = "basic"
	}
	if !strings.Contains(format, "/") {
		format = "audio/" + format
	}
	return scheme + format + ";base64," + data
}
