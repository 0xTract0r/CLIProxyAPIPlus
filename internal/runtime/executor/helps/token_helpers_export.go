package helps

import (
	"github.com/MoeForge/moego/ojson"
	"github.com/tidwall/gjson"
)

func GetTokenizer(model string) (*TokenizerWrapper, error) {
	return getTokenizer(model)
}

func TokenizerForModel(model string) (*TokenizerWrapper, error) {
	return tokenizerForModel(model)
}

func CountOpenAIChatTokens(enc *TokenizerWrapper, payload []byte) (int64, error) {
	return countOpenAIChatTokens(enc, payload)
}

func CountClaudeChatTokens(enc *TokenizerWrapper, payload []byte) (int64, error) {
	return countClaudeChatTokens(enc, payload)
}

func BuildOpenAIUsageJSON(count int64) []byte {
	return buildOpenAIUsageJSON(count)
}

// CollectOpenAIContent bridges the executor's gjson token path to the v8-migrated
// ojson collector. Re-parsing the raw node (established gjson→ojson bridge pattern
// used across the codebase) is the same JSON with no behavior change.
func CollectOpenAIContent(content gjson.Result, segments *[]string) {
	collectOpenAIContent(ojson.ParseBytes([]byte(content.Raw)), segments)
}
