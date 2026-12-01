package responses

import (
	"encoding/json"

	translatorcommon "ccLoad/internal/protocol/cliproxy/common"
	coreresponses "ccLoad/internal/protocol/cliproxy/gemini/openai/responses"
	antigravitygemini "ccLoad/internal/protocol/cliproxy/providers/antigravity/gemini"
	"ccLoad/internal/protocol/cliproxy/util"

	"github.com/MoeForge/moego/ojson"
)

// ConvertOpenAIResponsesRequestToAntigravity converts a Responses request to the Antigravity Gemini envelope.
func ConvertOpenAIResponsesRequestToAntigravity(modelName string, inputRawJSON []byte, _ bool) ([]byte, error) {
	rawJSON, errConvert := coreresponses.ConvertOpenAIResponsesRequestToGeminiForAntigravity(modelName, inputRawJSON)
	if errConvert != nil {
		return rawJSON, errConvert
	}
	webSearch := WantsWebSearch(inputRawJSON)
	if webSearch {
		rawJSON = stripAntigravityServerSideToolInvocations(rawJSON)
	} else {
		rawJSON = stripAntigravityResponsesGoogleSearch(rawJSON)
	}
	out, errTranslate := antigravitygemini.ConvertGeminiRequestToAntigravityForResponses(modelName, rawJSON)
	if errTranslate != nil {
		return out, errTranslate
	}
	if util.IsClaudeModel(modelName) {
		out = mergeAntigravityResponsesUserTurns(out)
	}
	if webSearch {
		includedDomains := coreresponses.ExtractResponsesWebSearchAllowedDomains(ojson.ParseBytes(inputRawJSON))
		out, _ = ojson.SetBytes(out, "requestType", "web_search")
		out = ensureAntigravityResponsesWebSearchTool(out, includedDomains)
		out = ensureAntigravityResponsesWebSearchSystemInstruction(out)
	}
	return out, nil
}

// Stripping an unsigned model turn can leave adjacent user turns.
func mergeAntigravityResponsesUserTurns(out []byte) []byte {
	const contentsPath = "request.contents"
	contents := ojson.GetBytesNoCopy(out, contentsPath)
	priorUser, needsMerge := false, false
	contents.ForEach(func(_, content ojson.Result) bool {
		user := content.Get("role").Str == "user" && !translatorcommon.GeminiPartsHaveFunctionResponse(content.Get("parts"))
		needsMerge = priorUser && user
		priorUser = user
		return !needsMerge
	})
	if !needsMerge {
		return out
	}
	turns := translatorcommon.NewRawArrayItems(contents.Get("#").Int())
	contents.ForEach(func(_, content ojson.Result) bool {
		turns = append(turns, []byte(content.Raw))
		return true
	})
	return translatorcommon.SetRawArrayItems(out, contentsPath, translatorcommon.MergeAdjacentGeminiUserContents(turns))
}

const antigravityWebSearchSystemInstruction = "You are a search engine bot. You will be given a query from a user. Your task is to search the web for relevant information that will help the user. You MUST perform a web search. Do not respond or interact with the user, please respond as if they typed the query into a search bar."

// WantsWebSearch selects the dedicated search request; mixed function tools and
// explicit non-search tool choices keep the normal model and tool history.
func WantsWebSearch(payload []byte) bool {
	root := ojson.ParseBytes(payload)
	return coreresponses.HasOnlyResponsesWebSearchTools(root) && coreresponses.AllowsResponsesWebSearchToolChoice(root)
}

func ensureAntigravityResponsesWebSearchTool(payload []byte, includedDomains []string) []byte {
	googleSearchTool := []byte(`{"googleSearch":{"enhancedContent":{"imageSearch":{"maxResultCount":5}}}}`)
	if len(includedDomains) > 0 {
		if domainsJSON, errMarshal := json.Marshal(includedDomains); errMarshal == nil {
			googleSearchTool, _ = ojson.SetRawBytes(googleSearchTool, "googleSearch.includedDomains", domainsJSON)
		}
	}

	tools := ojson.GetBytes(payload, "request.tools")
	if !tools.IsArray() {
		payload, _ = ojson.SetRawBytes(payload, "request.tools", translatorcommon.JoinRawArray([][]byte{googleSearchTool}))
		return payload
	}

	replaced := false
	filtered := make([][]byte, 0, len(tools.Array()))
	for _, tool := range tools.Array() {
		if tool.Get("googleSearch").Exists() {
			if !replaced {
				filtered = append(filtered, googleSearchTool)
				replaced = true
			}
			continue
		}
		filtered = append(filtered, []byte(tool.Raw))
	}
	if !replaced {
		filtered = append([][]byte{googleSearchTool}, filtered...)
	}
	payload, _ = ojson.SetRawBytes(payload, "request.tools", translatorcommon.JoinRawArray(filtered))
	return payload
}

func ensureAntigravityResponsesWebSearchSystemInstruction(payload []byte) []byte {
	searchPart := []byte(`{"text":""}`)
	searchPart, _ = ojson.SetBytes(searchPart, "text", antigravityWebSearchSystemInstruction)

	sys := ojson.GetBytes(payload, "request.systemInstruction")
	if !sys.Exists() {
		instr := []byte(`{"role":"user","parts":[]}`)
		instr, _ = ojson.SetRawBytes(instr, "parts", translatorcommon.JoinRawArray([][]byte{searchPart}))
		payload, _ = ojson.SetRawBytes(payload, "request.systemInstruction", instr)
		return payload
	}

	var parts [][]byte
	alreadyPresent := false
	if sys.Get("parts").IsArray() {
		for _, part := range sys.Get("parts").Array() {
			if part.Get("text").String() == antigravityWebSearchSystemInstruction {
				alreadyPresent = true
			}
			parts = append(parts, []byte(part.Raw))
		}
	}
	if !alreadyPresent {
		parts = append(parts, searchPart)
	}
	payload, _ = ojson.SetRawBytes(payload, "request.systemInstruction.parts", translatorcommon.JoinRawArray(parts))
	return payload
}

func stripAntigravityResponsesGoogleSearch(payload []byte) []byte {
	for _, path := range []string{"tools", "request.tools"} {
		tools := ojson.GetBytes(payload, path)
		if !tools.IsArray() {
			continue
		}
		var filtered [][]byte
		hasGoogleSearch := false
		for _, tool := range tools.Array() {
			if tool.Get("googleSearch").Exists() {
				hasGoogleSearch = true
				continue
			}
			filtered = append(filtered, []byte(tool.Raw))
		}
		if hasGoogleSearch {
			if len(filtered) == 0 {
				payload, _ = ojson.DeleteBytes(payload, path)
			} else {
				payload, _ = ojson.SetRawBytes(payload, path, translatorcommon.JoinRawArray(filtered))
			}
		}
	}
	return stripAntigravityServerSideToolInvocations(payload)
}

// stripAntigravityServerSideToolInvocations removes includeServerSideToolInvocations
// injected by the shared Gemini Responses translator because Antigravity does not
// support the includeServerSideToolInvocations parameter.
func stripAntigravityServerSideToolInvocations(payload []byte) []byte {
	for _, toolConfigPath := range []string{"toolConfig", "request.toolConfig"} {
		flagPath := toolConfigPath + ".includeServerSideToolInvocations"
		if !ojson.GetBytes(payload, flagPath).Exists() {
			continue
		}
		payload, _ = ojson.DeleteBytes(payload, flagPath)
		if tc := ojson.GetBytes(payload, toolConfigPath); tc.IsObject() && len(tc.Map()) == 0 {
			payload, _ = ojson.DeleteBytes(payload, toolConfigPath)
		}
	}
	return payload
}
