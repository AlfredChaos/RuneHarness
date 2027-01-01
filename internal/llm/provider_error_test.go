package llm

import (
	"errors"
	"testing"

	"github.com/openai/openai-go/v3"

	"runeharness/internal/agent"
)

// 适配器把所有端点/网络失败包成 agent.ProviderError；上下文超长仍能经
// Unwrap 链被 errors.Is(ErrContextLength) 识别（reactive 压缩依赖它）。
func TestProviderErrorWrapsAPIErrors(t *testing.T) {
	if providerError(nil) != nil {
		t.Fatal("providerError(nil) must stay nil")
	}
	rate := providerError(classify(&openai.Error{StatusCode: 429, Message: "rate limit exceeded"}))
	if !agent.IsProviderError(rate) {
		t.Fatalf("429 must be a provider error: %v", rate)
	}
	if errors.Is(rate, agent.ErrContextLength) {
		t.Fatal("429 must not match ErrContextLength")
	}
	ctxLen := providerError(classify(&openai.Error{StatusCode: 400, Code: "context_length_exceeded"}))
	if !agent.IsProviderError(ctxLen) || !errors.Is(ctxLen, agent.ErrContextLength) {
		t.Fatalf("context-length error must stay both provider and ErrContextLength: %v", ctxLen)
	}
	// 幂等：已包装的错误不重复包。
	again := providerError(rate)
	if again != rate {
		t.Fatal("providerError must be idempotent")
	}
	// 普通错误（非适配器出口）不被打成 provider 错误。
	if agent.IsProviderError(errors.New("plain")) {
		t.Fatal("plain errors must not be provider errors")
	}
}
