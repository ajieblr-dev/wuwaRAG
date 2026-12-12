package rag

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// QueryRewriter optimizes and expands user queries for hybrid search.
type QueryRewriter interface {
	Rewrite(ctx context.Context, query string) (expandedQuery string, keywords []string, err error)
	RewriteWithHistory(ctx context.Context, query string, history []ChatMessage) (expandedQuery string, keywords []string, err error)
}

// RewrittenQuery holds the structured output of the rewriting step.
type RewrittenQuery struct {
	ExpandedQuery string   `json:"expanded_query"`
	Keywords      []string `json:"keywords"`
}

// LLMQueryRewriter uses the LLM with deterministic heuristic fallback.
type LLMQueryRewriter struct {
	llm *LLMClient
}

// NewQueryRewriter creates a new query rewriter.
func NewQueryRewriter(llm *LLMClient) *LLMQueryRewriter {
	return &LLMQueryRewriter{llm: llm}
}

var (
	reJSONBlock = regexp.MustCompile(`(?s)\{.*?\}`)
	reWords     = regexp.MustCompile(`[A-Za-z0-9'’\-]+`)
)

var researchIntentStopWords = map[string]bool{
	"riset": true, "teori": true, "analisis": true, "spekulasi": true, "hipotesis": true,
	"bedah": true, "research": true, "theory": true, "theorize": true, "speculate": true,
	"speculation": true, "analyze": true, "analysis": true,
}

// Rewrite expands a user's question with canonical entity names and extracts key search terms.
func (r *LLMQueryRewriter) Rewrite(ctx context.Context, query string) (string, []string, error) {
	return r.RewriteWithHistory(ctx, query, nil)
}

// RewriteWithHistory expands a follow-up or standalone question with conversation context.
func (r *LLMQueryRewriter) RewriteWithHistory(ctx context.Context, query string, history []ChatMessage) (string, []string, error) {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return "", nil, nil
	}

	// Heuristic fallback helper for history
	heuristicWithHistory := func() (string, []string) {
		kw := ExtractHeuristicKeywords(trimmed)
		seen := make(map[string]bool)
		for _, k := range kw {
			seen[strings.ToLower(k)] = true
		}
		for i := len(history) - 1; i >= 0; i-- {
			if strings.ToLower(history[i].Role) == "user" {
				prevKw := ExtractHeuristicKeywords(history[i].Content)
				for _, pk := range prevKw {
					if !seen[strings.ToLower(pk)] {
						seen[strings.ToLower(pk)] = true
						kw = append(kw, pk)
					}
				}
				break
			}
		}
		return trimmed, kw
	}

	// If no LLM available, use heuristic extraction immediately
	if r.llm == nil {
		expanded, kw := heuristicWithHistory()
		return expanded, kw, nil
	}

	var systemPrompt, userPrompt string
	researchMode := IsResearchQuery(trimmed)

	if researchMode {
		histSection := ""
		if len(history) > 0 {
			var histBuf strings.Builder
			start := 0
			if len(history) > 4 {
				start = len(history) - 4
			}
			for _, m := range history[start:] {
				role := strings.Title(strings.ToLower(m.Role))
				text := strings.TrimSpace(m.Content)
				if len(text) > 240 {
					text = text[:240] + "..."
				}
				histBuf.WriteString(fmt.Sprintf("%s: %s\n", role, text))
			}
			histSection = "Recent Conversation Context:\n" + histBuf.String() + "\n"
		}

		systemPrompt = `You are an expert search query optimizer and lore researcher for a Wuthering Waves game lore retrieval engine.
The user is asking a research or theory question that requires pulling BOTH direct matches and closely related lore context (aliases, linked entities, past Threnodians, Sentinels, and key quests).
Expand the query with the primary entity/topic AND up to 4 specific canon-related entity names or quest titles (for example: if researching Abraxas, output keywords ["Abraxas", "Abby", "Ovathrax", "Leviathan", "Dawn Breaks on Dark Tides"]; if researching Mengzhou Sentinel, output ["Hsin", "Moon Fox", "Mengzhou", "Xuanfang Hold"]).
NEVER output generic filler terms like "Wuthering Waves lore", "Frequency", "Resonance", "riset", "teori", or "history". Keep keywords strictly to 3-6 specific proper nouns or lore terms.

Return ONLY a JSON object with this exact schema:
{
  "expanded_query": "rich search query combining the core subject, known aliases, and linked lore entities",
  "keywords": ["SpecificEntity1", "AliasOrEntity2", "LinkedEntity3"]
}`
		userPrompt = fmt.Sprintf("%sResearch Request: %s\nJSON:", histSection, trimmed)
	} else if len(history) > 0 {
		var histBuf strings.Builder
		start := 0
		if len(history) > 4 {
			start = len(history) - 4
		}
		for _, m := range history[start:] {
			role := strings.Title(strings.ToLower(m.Role))
			text := strings.TrimSpace(m.Content)
			if len(text) > 240 {
				text = text[:240] + "..."
			}
			histBuf.WriteString(fmt.Sprintf("%s: %s\n", role, text))
		}

		systemPrompt = `You are an expert search query optimizer for a Wuthering Waves game lore retrieval engine.
Given recent conversation history and a user follow-up question, expand the question into a semantically dense query that resolves pronouns (he, she, it, they, his, her, that, this) and implicit references by incorporating characters, factions, Sentinels, and locations from the conversation context. Extract key search keywords.
IMPORTANT: Do NOT invent, assume, or hallucinate fictional entity names, institutions, or lore details not present in the question or context. If an entity name is unfamiliar (such as 'Abraxas'), keep it exactly as-is and do not append assumed words (e.g. do NOT add 'Research Institute').

Return ONLY a JSON object with this exact schema:
{
  "expanded_query": "concise query enriched with canonical names and context",
  "keywords": ["entity1", "entity2", "entity3"]
}

Examples:
- Turn 1: "Who is Geshu Lin?" -> ...
  Follow-up: "What was his fate in the battle?" -> {"expanded_query": "General Geshu Lin fate Battle of Norfall Curio Retroact Rain Retrograde", "keywords": ["Geshu Lin", "Norfall Curio", "Battle"]}
- Turn 1: "Tell me about Sentinel Jué" -> ...
  Follow-up: "Where is the chamber located?" -> {"expanded_query": "Sentinel Jué Mianloong Chamber Mt. Firmament temporal disruption", "keywords": ["Sentinel Jué", "Mianloong Chamber", "Mt. Firmament"]}
`
		userPrompt = fmt.Sprintf("Recent Conversation Context:\n%s\nCurrent Follow-up Question: %s\nJSON:", histBuf.String(), trimmed)
	} else {
		systemPrompt = `You are an expert search query optimizer for a Wuthering Waves game lore retrieval engine.
Given a user question, expand it into a semantically dense query that resolves pronouns, clarifies character names, factions, Sentinels, and locations, and extract key search keywords.
IMPORTANT: Do NOT invent, assume, or hallucinate fictional entity names, institutions, or lore details not present in the question or context. If an entity name is unfamiliar (such as 'Abraxas'), keep it exactly as-is and do not append assumed words (e.g. do NOT add 'Research Institute').

Return ONLY a JSON object with this exact schema:
{
  "expanded_query": "concise query enriched with canonical names and context",
  "keywords": ["entity1", "entity2", "entity3"]
}

Examples:
- "who is the girl with the umbrella?" -> {"expanded_query": "Yangyang Midnight Rangers Jinzhou companion sword user", "keywords": ["Yangyang", "Midnight Rangers", "Jinzhou"]}
- "carlotta echoes bomb" -> {"expanded_query": "Carlotta Montelli Averardo Vault Echoes sabotage Carnevale", "keywords": ["Carlotta", "Averardo Vault", "Montelli", "Carnevale"]}
- "sentinel of mengzhou" -> {"expanded_query": "Sentinel Hsin the Moon Fox Mengzhou Xuanfang Hold Civilization Capsule", "keywords": ["Sentinel Hsin", "Moon Fox", "Mengzhou", "Civilization Capsule"]}
`
		userPrompt = fmt.Sprintf("User Question: %s\nJSON:", trimmed)
	}

	timeout := 5 * time.Second
	if researchMode {
		timeout = 8 * time.Second
	}
	rewriteCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	resp, err := r.llm.GenerateRewrite(rewriteCtx, systemPrompt, userPrompt)
	if err != nil {
		// Graceful fallback to heuristic extraction
		expanded, kw := heuristicWithHistory()
		return expanded, kw, nil
	}

	jsonMatch := reJSONBlock.FindString(resp.Answer)
	if jsonMatch == "" {
		expanded, kw := heuristicWithHistory()
		return expanded, kw, nil
	}

	var parsed RewrittenQuery
	if err := json.Unmarshal([]byte(jsonMatch), &parsed); err != nil {
		expanded, kw := heuristicWithHistory()
		return expanded, kw, nil
	}

	expanded := strings.TrimSpace(parsed.ExpandedQuery)
	if expanded == "" {
		expanded = trimmed
	}

	keywords := make([]string, 0, len(parsed.Keywords)+4)
	seen := make(map[string]bool)
	for _, kw := range parsed.Keywords {
		kw = strings.TrimSpace(kw)
		if kw != "" && len(kw) >= 2 && !seen[strings.ToLower(kw)] {
			seen[strings.ToLower(kw)] = true
			keywords = append(keywords, kw)
		}
	}

	// Always guarantee that core keywords extracted from user's raw prompt/history are included
	_, rawKw := heuristicWithHistory()
	for _, rk := range rawKw {
		rk = strings.TrimSpace(rk)
		if rk != "" && len(rk) >= 2 && !seen[strings.ToLower(rk)] {
			seen[strings.ToLower(rk)] = true
			keywords = append(keywords, rk)
		}
	}

	// Decompose multi-word keywords to ensure individual significant terms are also searched in Qdrant
	var individualTerms []string
	for _, kw := range keywords {
		subWords := reWords.FindAllString(kw, -1)
		if len(subWords) > 1 {
			for _, sw := range subWords {
				swLow := strings.ToLower(sw)
				if len(sw) >= 3 && !seen[swLow] && !stopWords[swLow] && !researchIntentStopWords[swLow] {
					seen[swLow] = true
					individualTerms = append(individualTerms, sw)
				}
			}
		}
	}
	keywords = append(keywords, individualTerms...)

	if len(keywords) == 0 {
		_, keywords = heuristicWithHistory()
	}

	return expanded, keywords, nil
}

// ExtractHeuristicKeywords extracts named entities, capitalized words, and significant content terms.
func ExtractHeuristicKeywords(text string) []string {
	words := reWords.FindAllString(text, -1)
	var keywords []string
	seen := make(map[string]bool)

	// 1. First pass: Collect multi-word capitalized phrases or single capitalized words
	var capBuffer []string
	for _, w := range words {
		if len(w) > 0 && w[0] >= 'A' && w[0] <= 'Z' && !stopWords[strings.ToLower(w)] && !researchIntentStopWords[strings.ToLower(w)] {
			capBuffer = append(capBuffer, w)
		} else {
			if len(capBuffer) > 0 {
				phrase := strings.Join(capBuffer, " ")
				if !seen[strings.ToLower(phrase)] {
					seen[strings.ToLower(phrase)] = true
					keywords = append(keywords, phrase)
				}
				capBuffer = nil
			}
		}
	}
	if len(capBuffer) > 0 {
		phrase := strings.Join(capBuffer, " ")
		if !seen[strings.ToLower(phrase)] {
			seen[strings.ToLower(phrase)] = true
			keywords = append(keywords, phrase)
		}
	}

	// 2. Second pass: Collect remaining non-stop words if keywords are few
	for _, w := range words {
		low := strings.ToLower(w)
		if len(w) >= 3 && !stopWords[low] && !researchIntentStopWords[low] && !seen[low] {
			seen[low] = true
			keywords = append(keywords, w)
		}
	}

	return keywords
}
