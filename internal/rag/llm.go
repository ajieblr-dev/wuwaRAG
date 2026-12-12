package rag

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// ChatMessage represents a conversation turn.
type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// ChatResponse represents the response from an LLM.
type ChatResponse struct {
	Answer       string `json:"answer"`
	Model        string `json:"model"`
	TotalTokens  int    `json:"total_tokens"`
	PromptTokens int    `json:"prompt_tokens"`
}

// LLMClient generates responses using LiteLLM proxy or direct fallback.
type LLMClient struct {
	liteLLMURL   string
	liteLLMKey   string
	modelName    string
	opencodeKey  string
	geminiKey    string
	groqKey      string
	httpClient   *http.Client

	guardMu             sync.Mutex
	guardEnabled        bool
	minInterval         time.Duration
	maxPerMinute        int
	maxPerHour          int
	circuitCooldown     time.Duration
	lastOpenCodeCall    time.Time
	openCodeTimestamps  []time.Time
	openCodeBlockedTo   time.Time
	consecutiveFailures int
}

// NewLLMClient creates an LLM client connecting to the LiteLLM proxy.
func NewLLMClient(liteLLMURL, liteLLMKey, modelName, geminiKey, groqKey string) *LLMClient {
	if liteLLMURL == "" {
		liteLLMURL = "http://localhost:4000"
	}
	if modelName == "" {
		modelName = "wuwa-lore-model"
	}
	return &LLMClient{
		liteLLMURL:   strings.TrimRight(liteLLMURL, "/"),
		liteLLMKey:   liteLLMKey,
		modelName:    modelName,
		geminiKey:    geminiKey,
		groqKey:      groqKey,
		httpClient: &http.Client{
			Timeout: 100 * time.Second,
		},
	}
}

// SetOpenCodeKey configures the OpenCode Go API key used for direct fallback.
func (c *LLMClient) SetOpenCodeKey(key string) {
	c.opencodeKey = strings.TrimSpace(key)
}

// EnableOpenCodeProtection turns on sliding-window rate limiting and circuit breaking
// for OpenCode Go calls to prevent repeated burst traffic.
func (c *LLMClient) EnableOpenCodeProtection(minInterval time.Duration, maxPerMin, maxPerHour int, circuitCooldown time.Duration) {
	c.guardMu.Lock()
	defer c.guardMu.Unlock()
	c.guardEnabled = true
	c.minInterval = minInterval
	c.maxPerMinute = maxPerMin
	c.maxPerHour = maxPerHour
	if circuitCooldown <= 0 {
		circuitCooldown = 5 * time.Minute
	}
	c.circuitCooldown = circuitCooldown
}

func (c *LLMClient) isOpenCodeModel(model string) bool {
	return model == "wuwa-lore-model" || strings.Contains(strings.ToLower(model), "deepseek")
}

func (c *LLMClient) allowOpenCodeCall() (bool, string) {
	c.guardMu.Lock()
	defer c.guardMu.Unlock()

	if !c.guardEnabled {
		return true, ""
	}

	now := time.Now()
	if now.Before(c.openCodeBlockedTo) {
		rem := time.Until(c.openCodeBlockedTo).Round(time.Second)
		return false, fmt.Sprintf("OpenCode circuit breaker active (%s remaining)", rem)
	}

	if c.minInterval > 0 && !c.lastOpenCodeCall.IsZero() && now.Sub(c.lastOpenCodeCall) < c.minInterval {
		wait := (c.minInterval - now.Sub(c.lastOpenCodeCall)).Round(time.Millisecond)
		return false, fmt.Sprintf("OpenCode cooldown active (wait %s)", wait)
	}

	// Prune timestamps older than 1 hour and count minute/hour windows
	oneHourAgo := now.Add(-1 * time.Hour)
	oneMinAgo := now.Add(-1 * time.Minute)
	kept := c.openCodeTimestamps[:0]
	minCount := 0
	for _, ts := range c.openCodeTimestamps {
		if ts.After(oneHourAgo) {
			kept = append(kept, ts)
			if ts.After(oneMinAgo) {
				minCount++
			}
		}
	}
	c.openCodeTimestamps = kept

	if c.maxPerMinute > 0 && minCount >= c.maxPerMinute {
		return false, fmt.Sprintf("OpenCode per-minute limit reached (%d/%d rpm)", minCount, c.maxPerMinute)
	}
	if c.maxPerHour > 0 && len(c.openCodeTimestamps) >= c.maxPerHour {
		return false, fmt.Sprintf("OpenCode hourly budget reached (%d/%d rph)", len(c.openCodeTimestamps), c.maxPerHour)
	}

	c.lastOpenCodeCall = now
	c.openCodeTimestamps = append(c.openCodeTimestamps, now)
	return true, ""
}

func (c *LLMClient) recordOpenCodeResult(err error) {
	c.guardMu.Lock()
	defer c.guardMu.Unlock()

	if !c.guardEnabled {
		return
	}
	if err == nil {
		c.consecutiveFailures = 0
		return
	}

	c.consecutiveFailures++
	msg := err.Error()
	// Trip circuit breaker immediately on auth, policy, session, or rate-limit signals, or after 2 consecutive failures
	if strings.Contains(msg, "status 429") ||
		strings.Contains(msg, "status 403") ||
		strings.Contains(msg, "status 401") ||
		strings.Contains(msg, "status 400") ||
		strings.Contains(msg, "MissingSessionID") ||
		c.consecutiveFailures >= 2 {
		c.openCodeBlockedTo = time.Now().Add(c.circuitCooldown)
	}
}

type httpStatusError struct {
	status int
	body   string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("endpoint returned status %d: %s", e.status, e.body)
}

// Ping checks if the LiteLLM proxy or gateway endpoint is reachable.
func (c *LLMClient) Ping(ctx context.Context) error {
	pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	// 1. Try unauthenticated /health/liveliness first
	req, err := http.NewRequestWithContext(pingCtx, http.MethodGet, c.liteLLMURL+"/health/liveliness", nil)
	if err == nil {
		if resp, err := c.httpClient.Do(req); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				return nil
			}
		}
	}

	// 2. Fall back to /health with Bearer key if configured
	req2, err := http.NewRequestWithContext(pingCtx, http.MethodGet, c.liteLLMURL+"/health", nil)
	if err != nil {
		return err
	}
	if c.liteLLMKey != "" {
		req2.Header.Set("Authorization", "Bearer "+c.liteLLMKey)
	}
	resp2, err := c.httpClient.Do(req2)
	if err != nil {
		return err
	}
	defer resp2.Body.Close()
	if resp2.StatusCode >= 200 && resp2.StatusCode < 400 {
		return nil
	}
	return fmt.Errorf("gateway returned status %d", resp2.StatusCode)
}

// GenerateAnswer calls LiteLLM proxy with fallback handling for a single turn.
func (c *LLMClient) GenerateAnswer(ctx context.Context, systemPrompt, userQuery string) (*ChatResponse, error) {
	return c.GenerateConversation(ctx, systemPrompt, nil, userQuery)
}

// GenerateRewrite calls a fast non-reasoning model alias when available for low-latency query rewriting.
func (c *LLMClient) GenerateRewrite(ctx context.Context, systemPrompt, userQuery string) (*ChatResponse, error) {
	messages := make([]ChatMessage, 0, 2)
	if systemPrompt != "" {
		messages = append(messages, ChatMessage{Role: "system", Content: systemPrompt})
	}
	messages = append(messages, ChatMessage{Role: "user", Content: userQuery})

	rewriteModel := c.modelName
	if c.geminiKey != "" && c.modelName == "wuwa-lore-model" {
		rewriteModel = "wuwa-lore-gemini-lite"
	}
	resp, err := c.callOpenAICompatibleWithOptions(ctx, c.liteLLMURL+"/v1/chat/completions", c.liteLLMKey, rewriteModel, messages, nil, map[string]interface{}{"max_tokens": 512})
	if err == nil {
		return resp, nil
	}
	if c.geminiKey != "" {
		return c.callGeminiDirect(ctx, systemPrompt, nil, userQuery)
	}
	return nil, err
}

// GenerateConversation calls LiteLLM proxy with full multi-turn conversation history.
func (c *LLMClient) GenerateConversation(ctx context.Context, systemPrompt string, history []ChatMessage, userQuery string) (*ChatResponse, error) {
	messages := make([]ChatMessage, 0, len(history)+2)
	if systemPrompt != "" {
		messages = append(messages, ChatMessage{Role: "system", Content: systemPrompt})
	}
	for _, h := range history {
		role := strings.ToLower(strings.TrimSpace(h.Role))
		if role != "user" && role != "assistant" {
			continue
		}
		content := strings.TrimSpace(h.Content)
		if content == "" {
			continue
		}
		messages = append(messages, ChatMessage{Role: role, Content: content})
	}
	messages = append(messages, ChatMessage{Role: "user", Content: userQuery})

	// 1. Try LiteLLM Proxy (guarded if targeting OpenCode Go)
	var err error
	var proxyReachable bool
	if !c.isOpenCodeModel(c.modelName) {
		var resp *ChatResponse
		resp, err = c.callOpenAICompatibleWithOptions(ctx, c.liteLLMURL+"/v1/chat/completions", c.liteLLMKey, c.modelName, messages, nil, nil)
		if err == nil {
			return resp, nil
		}
		var stErr *httpStatusError
		proxyReachable = errors.As(err, &stErr)
	} else if allowed, reason := c.allowOpenCodeCall(); allowed {
		proxyExtra := map[string]interface{}{"reasoning_effort": "low"}
		var resp *ChatResponse
		resp, err = c.callOpenAICompatibleWithOptions(ctx, c.liteLLMURL+"/v1/chat/completions", c.liteLLMKey, c.modelName, messages, nil, proxyExtra)
		c.recordOpenCodeResult(err)
		if err == nil {
			return resp, nil
		}
		var stErr *httpStatusError
		proxyReachable = errors.As(err, &stErr)
	} else {
		err = fmt.Errorf("%s", reason)
		// Rate-limited locally; try safe Gemini proxy fallback if configured
		if c.geminiKey != "" {
			if resp, errGemProxy := c.callOpenAICompatibleWithOptions(ctx, c.liteLLMURL+"/v1/chat/completions", c.liteLLMKey, "wuwa-lore-gemini-lite", messages, nil, nil); errGemProxy == nil {
				return resp, nil
			}
		}
	}

	// Do not cascade to direct fallbacks if the caller's context was already canceled or timed out
	if ctx.Err() != nil {
		return nil, err
	}

	// 2. Direct Fallback to OpenCode Go ONLY when LiteLLM itself was unreachable (never re-hit OpenCode after an upstream HTTP error)
	if c.opencodeKey != "" && !proxyReachable {
		if allowed, _ := c.allowOpenCodeCall(); allowed {
			resp, errOpenCode := c.callOpenAICompatibleWithOptions(
				ctx,
				"https://opencode.ai/zen/go/v1/chat/completions",
				c.opencodeKey,
				"deepseek-v4.1-flash",
				messages,
				map[string]string{"x-opencode-session": "wuwa-rag-direct"},
				map[string]interface{}{"reasoning_effort": "low", "max_tokens": 12288},
			)
			c.recordOpenCodeResult(errOpenCode)
			if errOpenCode == nil {
				resp.Model = "opencode/" + resp.Model + " (direct fallback)"
				return resp, nil
			}
		}
	}

	// 3. Direct Fallback to Groq if key is present
	if c.groqKey != "" {
		resp, errGroq := c.callOpenAICompatible(ctx, "https://api.groq.com/openai/v1/chat/completions", c.groqKey, "llama-3.3-70b-versatile", messages)
		if errGroq == nil {
			resp.Model = "groq/" + resp.Model + " (direct fallback)"
			return resp, nil
		}
	}

	// 4. Direct Fallback to Gemini if key is present
	if c.geminiKey != "" {
		resp, errGemini := c.callGeminiDirect(ctx, systemPrompt, history, userQuery)
		if errGemini == nil {
			return resp, nil
		}
	}

	// 5. Return LiteLLM error or informative error
	return nil, fmt.Errorf("all LLM providers failed: LiteLLM proxy error: %w", err)
}

func (c *LLMClient) callOpenAICompatible(ctx context.Context, endpoint, apiKey, model string, messages []ChatMessage) (*ChatResponse, error) {
	return c.callOpenAICompatibleWithOptions(ctx, endpoint, apiKey, model, messages, nil, nil)
}

func (c *LLMClient) callOpenAICompatibleWithOptions(ctx context.Context, endpoint, apiKey, model string, messages []ChatMessage, extraHeaders map[string]string, extraBody map[string]interface{}) (*ChatResponse, error) {
	reqBody := map[string]interface{}{
		"model":       model,
		"messages":    messages,
		"temperature": 0.2,
		"max_tokens":  6144,
	}
	for k, v := range extraBody {
		reqBody[k] = v
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, v := range extraHeaders {
		if k != "" && v != "" {
			req.Header.Set(k, v)
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("request to %s failed: %w", endpoint, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBytes, _ := io.ReadAll(resp.Body)
		return nil, &httpStatusError{status: resp.StatusCode, body: string(respBytes)}
	}

	var chatCompletion struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&chatCompletion); err != nil {
		return nil, fmt.Errorf("failed to decode response: %w", err)
	}

	if len(chatCompletion.Choices) == 0 {
		return nil, fmt.Errorf("no completion choices returned")
	}

	ans := strings.TrimSpace(chatCompletion.Choices[0].Message.Content)
	if ans == "" {
		return nil, fmt.Errorf("model returned empty answer")
	}

	return &ChatResponse{
		Answer:       ans,
		Model:        chatCompletion.Model,
		TotalTokens:  chatCompletion.Usage.TotalTokens,
		PromptTokens: chatCompletion.Usage.PromptTokens,
	}, nil
}

func (c *LLMClient) callGeminiDirect(ctx context.Context, systemPrompt string, history []ChatMessage, userQuery string) (*ChatResponse, error) {
	endpoint := fmt.Sprintf("https://generativelanguage.googleapis.com/v1beta/models/gemini-3.5-flash-lite:generateContent?key=%s", c.geminiKey)

	contents := make([]map[string]interface{}, 0, len(history)+1)
	for _, h := range history {
		role := "user"
		if strings.ToLower(strings.TrimSpace(h.Role)) == "assistant" {
			role = "model"
		}
		cText := strings.TrimSpace(h.Content)
		if cText != "" {
			contents = append(contents, map[string]interface{}{
				"role": role,
				"parts": []map[string]interface{}{
					{"text": cText},
				},
			})
		}
	}
	contents = append(contents, map[string]interface{}{
		"role": "user",
		"parts": []map[string]interface{}{
			{"text": userQuery},
		},
	})

	reqPayload := map[string]interface{}{
		"system_instruction": map[string]interface{}{
			"parts": []map[string]interface{}{
				{"text": systemPrompt},
			},
		},
		"contents": contents,
		"generationConfig": map[string]interface{}{
			"temperature":     0.2,
			"maxOutputTokens": 4096,
		},
	}

	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("direct gemini request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		respBytes, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("direct gemini returned status %d: %s", resp.StatusCode, string(respBytes))
	}

	var geminiResp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text string `json:"text"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
		UsageMetadata struct {
			PromptTokenCount int `json:"promptTokenCount"`
			TotalTokenCount  int `json:"totalTokenCount"`
		} `json:"usageMetadata"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&geminiResp); err != nil {
		return nil, err
	}

	if len(geminiResp.Candidates) == 0 || len(geminiResp.Candidates[0].Content.Parts) == 0 {
		return nil, fmt.Errorf("gemini returned no candidates")
	}

	var sb strings.Builder
	for _, p := range geminiResp.Candidates[0].Content.Parts {
		if p.Text != "" {
			sb.WriteString(p.Text)
		}
	}
	answer := strings.TrimSpace(sb.String())
	if answer == "" {
		return nil, fmt.Errorf("gemini returned empty content")
	}

	return &ChatResponse{
		Answer:       answer,
		Model:        "gemini-3.5-flash-lite (direct fallback)",
		TotalTokens:  geminiResp.UsageMetadata.TotalTokenCount,
		PromptTokens: geminiResp.UsageMetadata.PromptTokenCount,
	}, nil
}
