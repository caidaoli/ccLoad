package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	_ "image/jpeg"
	"image/png"
	"strings"

	"ccLoad/internal/model"
	"ccLoad/internal/util"

	"github.com/tidwall/gjson"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

/**
 * @brief Jev 与 SubQ 对压缩前完整请求的字节上限。
 */
const reasoningImageRequestLimit = 32 << 20

/**
 * @brief 判档用的内联图片，独立于文本裁剪和脱敏。
 */
type reasoningImage struct {
	mime       string      ///< 经图片头核对的 MIME 类型。
	data       string      ///< 标准 Base64，不含 data URL 前缀。
	dimensions image.Point ///< 图片头声明的像素宽高。
}

/**
 * @brief 提取客户端已提供的图片，不访问外部 URL 或解析上游文件标识。
 * @param part Chat、Responses、Claude 或 Gemini 的媒体块。
 * @return 图片及其原始编码，失败时为空值。
 * @return 格式、编码和图片头有效时为真。
 */
func parseReasoningImage(part gjson.Result) (reasoningImage, bool) {
	var mime, data string
	switch part.Get("type").Str {
	case "image_url", "input_image", "computer_screenshot":
		url := part.Get("image_url")
		if url.IsObject() {
			url = url.Get("url")
		}
		header, payload, ok := strings.Cut(url.Str, ",")
		header = strings.ToLower(header)
		if !ok || !strings.HasPrefix(header, "data:") || !strings.HasSuffix(header, ";base64") {
			return reasoningImage{}, false
		}
		mime, data = header[len("data:"):len(header)-len(";base64")], payload
	case "image":
		source := part.Get("source")
		if source.Get("type").Str != "base64" {
			return reasoningImage{}, false
		}
		mime, data = source.Get("media_type").Str, source.Get("data").Str
	case "":
		if part.Get("fileData").Exists() || part.Get("file_data").Exists() {
			return reasoningImage{}, false
		}
		inline := part.Get("inlineData")
		if !inline.Exists() {
			inline = part.Get("inline_data")
		}
		mime, data = inline.Get("mimeType").Str, inline.Get("data").Str
		if mime == "" {
			mime = inline.Get("mime_type").Str
		}
	default:
		return reasoningImage{}, false
	}
	mime = strings.ToLower(mime)
	if mime == "image/jpg" {
		mime = "image/jpeg"
	}
	if mime != "image/png" && mime != "image/jpeg" && mime != "image/webp" {
		return reasoningImage{}, false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(data)
	if err != nil {
		return reasoningImage{}, false
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || "image/"+format != mime || cfg.Width <= 0 || cfg.Height <= 0 {
		return reasoningImage{}, false
	}
	if strings.ContainsAny(data, "\r\n") {
		data = base64.StdEncoding.EncodeToString(raw)
	}
	return reasoningImage{mime: mime, data: data, dimensions: image.Pt(cfg.Width, cfg.Height)}, true
}

/**
 * @brief 按实际模型识别图片协议，不能用未知文本模型的 Jev 默认模板推断图片支持。
 * @param actualModel 经渠道重定向后的模型名。
 * @return 图片协议名，未知模型返回空字符串。
 */
func reasoningImageProtocol(actualModel string) string {
	name := strings.ToLower(strings.TrimSpace(model.RoutingModelName(actualModel)))
	if name == "subq-snap-latest" {
		return "subq"
	}
	template := reasoningModelTemplate(actualModel)
	if template.ID == "jev" && !strings.HasPrefix(name, "jev-") {
		return ""
	}
	return template.ID
}

/**
 * @brief 生成各决策接口接受的有序图片输入，未知模型不接收图片。
 * @param ctx 判档预算，在处理多张截图时逐张检查取消。
 * @param body 含纯文本 state 或 input 的原生请求，就地添加附件。
 * @param family 判档模型的图片协议。
 * @param transcript 文本脱敏后的本轮输入。
 * @return 无法完整表示全部图片时返回错误，取消时返回上下文错误，成功为 nil。
 */
func attachReasoningImages(ctx context.Context, body map[string]any, family string, transcript reasoningProjection) error {
	images := transcript.images
	switch family {
	case "openai":
		parts := []map[string]any{{"type": "input_text", "text": body["input"]}}
		for _, img := range images {
			parts = append(parts, map[string]any{"type": "input_image", "image_url": img.dataURL()})
		}
		body["input"] = []map[string]any{{"role": "user", "content": parts}}
	case "gemini":
		if len(images) > 100 {
			return errors.New("too many Gemini decision images")
		}
		parts := []map[string]any{{"type": "text", "text": body["input"]}}
		for _, img := range images {
			parts = append(parts, map[string]any{"type": "image", "mime_type": img.mime, "data": img.data})
		}
		body["input"] = parts
	case "subq":
		if len(images) > 16 {
			return errors.New("too many SubQ decision images")
		}
		var total int
		parts := make([]map[string]string, len(images))
		for i, img := range images {
			size := img.size()
			total += size
			if size > 4<<20 || total > 23<<20 {
				return errors.New("decision image exceeds SubQ size limit")
			}
			parts[i] = map[string]string{"mediaType": img.mime, "base64": img.data}
		}
		body["images"] = parts
	case "aliyun":
		if len(images) > 4 {
			return errors.New("too many Aliyun decision images")
		}
		parts := make([]map[string]string, len(images))
		for i, img := range images {
			parts[i] = map[string]string{"url": img.dataURL()}
		}
		body["images"] = parts
	case "vllm-sr":
		parts := make([]string, len(images))
		for i, img := range images {
			if img.size() > 8_000_000 || !img.withinPixelLimit() {
				return errors.New("vllm-sr decision image size exceeded")
			}
			parts[i] = img.dataURL()
		}
		body["images"] = parts
	case "jev":
		assets := make(map[string]any, len(images))
		refs := make([]string, len(images))
		var total int
		for i, img := range images {
			if err := ctx.Err(); err != nil {
				return err
			}
			asset, err := img.jevAsset()
			if err != nil {
				return err
			}
			total += len(asset["data_base64"])
			if total > reasoningImageRequestLimit {
				return errors.New("decision images exceed Jev request limit")
			}
			refs[i] = util.NewUUIDv4()
			assets[refs[i]] = asset
		}
		body["assets"] = assets
		body["state"] = map[string]any{"conversation": transcript.text, "images": refs}
	default:
		return errors.New("decision model does not support images")
	}
	return ctx.Err()
}

/**
 * @brief 构造无需外部访问的图片 URL。
 * @return 含媒体类型和 Base64 数据的 data URL。
 */
func (img reasoningImage) dataURL() string {
	return "data:" + img.mime + ";base64," + img.data
}

/**
 * @brief 按已校验的 Base64 计算供应商使用的文件大小。
 * @return 解码后的字节数。
 */
func (img reasoningImage) size() int {
	return base64.RawStdEncoding.DecodedLen(len(strings.TrimRight(img.data, "=")))
}

/**
 * @brief 限制 vllm-sr 输入及本地缩放的解码像素数。
 * @return 图片未超出 1600 万像素时为真。
 */
func (img reasoningImage) withinPixelLimit() bool {
	return img.dimensions.X <= 16_000_000/img.dimensions.Y
}

/**
 * @brief 将图片适配到 Jev 的 PNG/JPEG 和每边 280–1568 像素限制。
 * @return 不裁剪的原图或等比缩放、补白后的副本，失败为 nil。
 * @return 超出安全解码范围或缩放编解码失败时返回错误，成功为 nil。
 */
func (img reasoningImage) jevAsset() (map[string]string, error) {
	const minSide, maxSide = 280, 1568
	if !img.withinPixelLimit() || img.size() > 16<<20 {
		return nil, errors.New("decision image exceeds Jev size limit")
	}
	format := strings.TrimPrefix(img.mime, "image/")
	w, h := img.dimensions.X, img.dimensions.Y
	if max(w, h) > maxSide || min(w, h) < minSide || format == "webp" {
		src, _, err := image.Decode(base64.NewDecoder(base64.StdEncoding, strings.NewReader(img.data)))
		if err != nil {
			return nil, err
		}
		if edge := max(w, h); edge > maxSide {
			w, h = max(1, w*maxSide/edge), max(1, h*maxSide/edge)
		}
		dst := image.NewRGBA(image.Rect(0, 0, max(w, minSide), max(h, minSide)))
		draw.Draw(dst, dst.Bounds(), image.White, image.Point{}, draw.Src)
		offset := dst.Bounds().Max.Sub(image.Pt(w, h)).Div(2)
		draw.ApproxBiLinear.Scale(dst, image.Rect(0, 0, w, h).Add(offset), src, src.Bounds(), draw.Over, nil)
		var out bytes.Buffer
		encoder := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := encoder.Encode(&out, dst); err != nil {
			return nil, err
		}
		format, img.data = "png", base64.StdEncoding.EncodeToString(out.Bytes())
	}
	return map[string]string{"type": "image", "format": format, "data_base64": img.data}, nil
}
