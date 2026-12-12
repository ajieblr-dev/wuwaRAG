package rag

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ajieblr-dev/wuwaRAG/internal/qdrant"
)

var reResearchIntent = regexp.MustCompile(`(?i)\b(riset|teori|analisis|spekulasi|hipotesis|research|theory|theorize|speculate|speculation|analyze|analysis|deep\s+dive|lore\s+dive|bedah\s+lore)\b`)

// IsResearchQuery reports whether the user prompt asks for deeper lore research, theory building, or speculative synthesis.
func IsResearchQuery(question string) bool {
	return reResearchIntent.MatchString(question)
}

// SourceSnippet represents a retrieved piece of lore used as evidence.
type SourceSnippet struct {
	ID           string   `json:"id"`
	DatasetCode  string   `json:"dataset_code,omitempty"`
	Title        string   `json:"title"`
	PageTitle    string   `json:"page_title,omitempty"`
	Section      string   `json:"section"`
	SectionTitle string   `json:"section_title,omitempty"`
	Subsection   string   `json:"subsection,omitempty"`
	Speakers     []string `json:"speakers,omitempty"`
	Content      string   `json:"content"`
	ChunkText    string   `json:"chunk_text,omitempty"`
	Score        float64  `json:"score"`
}

// QueryResult represents the complete RAG response.
type QueryResult struct {
	Question    string          `json:"question"`
	Answer      string          `json:"answer"`
	Sources     []SourceSnippet `json:"sources"`
	Model       string          `json:"model"`
	LatencyMs   int64           `json:"latency_ms"`
	TotalTokens int             `json:"total_tokens,omitempty"`
}

// Option configures Service settings.
type Option func(*Service)

// WithHybridSearch enables or disables vector + keyword hybrid search.
func WithHybridSearch(enabled bool) Option {
	return func(s *Service) {
		s.hybridEnabled = enabled
	}
}

// WithQueryRewriter configures the query rewriter component.
func WithQueryRewriter(rewriter QueryRewriter) Option {
	return func(s *Service) {
		s.queryRewriter = rewriter
	}
}

// WithQueryRewriteEnabled enables or disables LLM query rewriting.
func WithQueryRewriteEnabled(enabled bool) Option {
	return func(s *Service) {
		s.queryRewriteEnabled = enabled
	}
}

// WithRRFConstant configures the k constant in 1/(k + rank).
func WithRRFConstant(k int) Option {
	return func(s *Service) {
		if k > 0 {
			s.rrfK = k
		}
	}
}

// WithCandidatePoolSize configures how many vector and keyword candidates are retrieved before fusion.
func WithCandidatePoolSize(size int) Option {
	return func(s *Service) {
		if size > 0 {
			s.candidatePoolSize = size
		}
	}
}

// WithAnswerCacheTTL configures how long identical Q&A responses are cached to prevent duplicate LLM calls.
func WithAnswerCacheTTL(ttl time.Duration) Option {
	return func(s *Service) {
		s.cacheTTL = ttl
	}
}

type cachedAnswer struct {
	result    *QueryResult
	expiresAt time.Time
}

type inflightAnswer struct {
	done chan struct{}
	res  *QueryResult
	err  error
}

// Service coordinates retrieval from Qdrant and answer generation from LiteLLM.
type Service struct {
	qdrant              *qdrant.Client
	embedder            Embedder
	llm                 *LLMClient
	collection          string
	topK                int
	scoreThreshold      float64
	queryRewriter       QueryRewriter
	hybridEnabled       bool
	queryRewriteEnabled bool
	rrfK                int
	candidatePoolSize   int

	cacheMu  sync.Mutex
	cacheTTL time.Duration
	cache    map[string]cachedAnswer
	inflight map[string]*inflightAnswer
}

// NewService creates a new RAG orchestration service.
func NewService(qdrantClient *qdrant.Client, embedder Embedder, llm *LLMClient, collection string, topK int, scoreThreshold float64, opts ...Option) *Service {
	if collection == "" {
		collection = "wuwa_lore"
	}
	if topK <= 0 {
		topK = 5
	}
	s := &Service{
		qdrant:              qdrantClient,
		embedder:            embedder,
		llm:                 llm,
		collection:          collection,
		topK:                topK,
		scoreThreshold:      scoreThreshold,
		hybridEnabled:       false,
		queryRewriteEnabled: false,
		rrfK:                60,
		candidatePoolSize:   25,
		cacheTTL:            10 * time.Minute,
		cache:               make(map[string]cachedAnswer),
		inflight:            make(map[string]*inflightAnswer),
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// PingLLM checks if the LLM gateway is reachable.
func (s *Service) PingLLM(ctx context.Context) error {
	if s.llm == nil {
		return fmt.Errorf("no LLM client configured")
	}
	return s.llm.Ping(ctx)
}

// SearchOnly retrieves relevant context snippets without calling the LLM.
func (s *Service) SearchOnly(ctx context.Context, query string, limit int) ([]SourceSnippet, error) {
	return s.SearchOnlyWithHistory(ctx, query, nil, limit)
}

// SearchOnlyWithHistory retrieves relevant context snippets, taking conversation history into account during query rewriting.
func (s *Service) SearchOnlyWithHistory(ctx context.Context, query string, history []ChatMessage, limit int) ([]SourceSnippet, error) {
	if limit <= 0 {
		limit = s.topK
	}

	searchQuery := query
	var keywords []string

	// 1. Pre-Retrieval: Query Rewriting / Expansion with history
	if s.queryRewriteEnabled && s.queryRewriter != nil {
		expanded, kw, err := s.queryRewriter.RewriteWithHistory(ctx, query, history)
		if err == nil && expanded != "" {
			if !strings.Contains(strings.ToLower(expanded), strings.ToLower(query)) {
				searchQuery = strings.TrimSpace(query + " " + expanded)
			} else {
				searchQuery = expanded
			}
			keywords = kw
		}
	}

	rawKeywords := ExtractHeuristicKeywords(query)
	// Prioritize user's raw entities first, preferring properly cased versions from QueryRewriter when available
	rewrittenCase := make(map[string]string, len(keywords))
	for _, kw := range keywords {
		low := strings.ToLower(strings.TrimSpace(kw))
		if low != "" {
			if _, exists := rewrittenCase[low]; !exists {
				rewrittenCase[low] = strings.TrimSpace(kw)
			}
		}
	}

	mergedKeywords := make([]string, 0, len(rawKeywords)+len(keywords))
	seenKw := make(map[string]bool)
	for _, rk := range rawKeywords {
		low := strings.ToLower(strings.TrimSpace(rk))
		if low != "" && !seenKw[low] {
			seenKw[low] = true
			if cased, ok := rewrittenCase[low]; ok {
				mergedKeywords = append(mergedKeywords, cased)
			} else {
				mergedKeywords = append(mergedKeywords, rk)
			}
		}
	}
	for _, kw := range keywords {
		low := strings.ToLower(strings.TrimSpace(kw))
		if low != "" && !seenKw[low] {
			seenKw[low] = true
			mergedKeywords = append(mergedKeywords, kw)
		}
	}
	keywords = mergedKeywords

	// 2. Retrieval: Hybrid Search or Pure Vector
	if s.hybridEnabled {
		return s.hybridSearch(ctx, searchQuery, keywords, limit)
	}

	return s.vectorOnlySearch(ctx, searchQuery, limit)
}

func (s *Service) hybridSearch(ctx context.Context, searchQuery string, keywords []string, limit int) ([]SourceSnippet, error) {
	poolSize := s.candidatePoolSize
	if poolSize < limit*3 {
		poolSize = limit * 3
	}

	// A. Dense Vector candidate retrieval
	queryVec, err := s.embedder.Embed(ctx, searchQuery)
	if err != nil {
		return nil, fmt.Errorf("failed to generate query embedding: %w", err)
	}

	vectorPoints, err := s.qdrant.Search(ctx, s.collection, queryVec, poolSize, s.scoreThreshold)
	if err != nil {
		return nil, fmt.Errorf("qdrant vector search failed: %w", err)
	}

	// B. Lexical/Keyword candidate retrieval
	lexicalPoints, err := s.qdrant.ScrollByText(ctx, s.collection, keywords, poolSize)
	if err != nil {
		// Fallback to vector results if scroll isn't supported (e.g. mock test server)
		lexicalPoints = nil
	}

	// C. Reciprocal Rank Fusion & Reranking (deduplicates identical contents)
	snippets := ReciprocalRankFusion(vectorPoints, lexicalPoints, keywords, s.rrfK, limit)
	return snippets, nil
}

func (s *Service) vectorOnlySearch(ctx context.Context, searchQuery string, limit int) ([]SourceSnippet, error) {
	queryVec, err := s.embedder.Embed(ctx, searchQuery)
	if err != nil {
		return nil, fmt.Errorf("failed to generate query embedding: %w", err)
	}

	fetchLimit := limit * 2
	scoredPoints, err := s.qdrant.Search(ctx, s.collection, queryVec, fetchLimit, s.scoreThreshold)
	if err != nil {
		return nil, fmt.Errorf("qdrant search failed: %w", err)
	}

	seenContent := make(map[string]bool)
	var snippets []SourceSnippet
	for _, p := range scoredPoints {
		if len(snippets) >= limit {
			break
		}
		snip := ConvertPointToSnippet(p)
		contentKey := strings.TrimSpace(snip.Content)
		if len(contentKey) > 160 {
			contentKey = contentKey[:160]
		}
		fingerprint := snip.Title + "::" + contentKey
		if seenContent[fingerprint] {
			continue
		}
		seenContent[fingerprint] = true
		snippets = append(snippets, snip)
	}
	return snippets, nil
}

// AnswerQuestion executes the full RAG pipeline for a single question.
func (s *Service) AnswerQuestion(ctx context.Context, question string) (*QueryResult, error) {
	return s.AnswerConversation(ctx, question, nil)
}

// AnswerConversation executes the full RAG pipeline with multi-turn conversation history.
func (s *Service) AnswerConversation(ctx context.Context, question string, history []ChatMessage) (*QueryResult, error) {
	start := time.Now()
	cacheKey := buildAnswerCacheKey(question, history)

	// Check cache and deduplicate concurrent identical queries (singleflight)
	var call *inflightAnswer
	if s.cacheTTL > 0 {
		s.cacheMu.Lock()
		if entry, ok := s.cache[cacheKey]; ok && time.Now().Before(entry.expiresAt) {
			cachedCopy := *entry.result
			cachedCopy.LatencyMs = time.Since(start).Milliseconds()
			s.cacheMu.Unlock()
			return &cachedCopy, nil
		}
		if existing, ok := s.inflight[cacheKey]; ok {
			s.cacheMu.Unlock()
			select {
			case <-existing.done:
				if existing.err != nil {
					return nil, existing.err
				}
				resCopy := *existing.res
				resCopy.LatencyMs = time.Since(start).Milliseconds()
				return &resCopy, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		call = &inflightAnswer{done: make(chan struct{})}
		s.inflight[cacheKey] = call
		s.cacheMu.Unlock()
	}

	finishInflight := func(res *QueryResult, err error) (*QueryResult, error) {
		if call != nil {
			s.cacheMu.Lock()
			if err == nil && res != nil && res.Model != "retrieval-fallback" && s.cacheTTL > 0 {
				if len(s.cache) >= 100 {
					// Evict expired entries or reset when full
					now := time.Now()
					for k, v := range s.cache {
						if now.After(v.expiresAt) {
							delete(s.cache, k)
						}
					}
					if len(s.cache) >= 100 {
						s.cache = make(map[string]cachedAnswer)
					}
				}
				resCopy := *res
				s.cache[cacheKey] = cachedAnswer{
					result:    &resCopy,
					expiresAt: time.Now().Add(s.cacheTTL),
				}
			}
			delete(s.inflight, cacheKey)
			call.res = res
			call.err = err
			close(call.done)
			s.cacheMu.Unlock()
		}
		return res, err
	}

	researchMode := IsResearchQuery(question)
	retrievalLimit := s.topK
	if researchMode && retrievalLimit < 10 {
		retrievalLimit = 10
	}

	// 1. Retrieve relevant lore snippets with contextual rewrite if history is present
	snippets, err := s.SearchOnlyWithHistory(ctx, question, history, retrievalLimit)
	if err != nil {
		return finishInflight(nil, err)
	}

	// 2. Build context block (cap oversized summary blobs so reasoning latency stays fast)
	const maxPerDocChars = 2400
	const maxTotalContextChars = 15000
	var contextBuilder strings.Builder
	if len(snippets) == 0 {
		contextBuilder.WriteString("No specific lore records found in the database for this query.\n")
	} else {
		for i, snip := range snippets {
			if contextBuilder.Len() >= maxTotalContextChars {
				break
			}
			docContent := snip.Content
			if len(docContent) > maxPerDocChars {
				docContent = docContent[:maxPerDocChars] + "\n...[truncated for brevity]"
			}
			contextBuilder.WriteString(fmt.Sprintf("--- [DOCUMENT %d: %s | %s] (Relevance: %.2f) ---\n", i+1, snip.Title, snip.Section, snip.Score))
			if snip.Subsection != "" {
				contextBuilder.WriteString(fmt.Sprintf("Objective / Scene: %s\n", snip.Subsection))
			}
			if len(snip.Speakers) > 0 {
				contextBuilder.WriteString(fmt.Sprintf("Speakers: %s\n", strings.Join(snip.Speakers, ", ")))
			}
			contextBuilder.WriteString(fmt.Sprintf("%s\n\n", docContent))
		}
	}

	systemPrompt := buildAnswerSystemPrompt(researchMode)
	userPrompt := buildAnswerUserPrompt(contextBuilder.String(), question, researchMode)

	// 3. Invoke LLM Gateway with history
	var answer string
	var modelUsed string
	var totalTokens int

	llmResp, err := s.llm.GenerateConversation(ctx, systemPrompt, history, userPrompt)
	if err != nil {
		// If LLM gateway fails, fall back to providing the retrieved context directly
		if len(snippets) > 0 {
			var fallbackAnswer strings.Builder
			fallbackAnswer.WriteString("(Notice: LLM Gateway unavailable; displaying direct retrieved lore records):\n\n")
			for _, snip := range snippets {
				fallbackAnswer.WriteString(fmt.Sprintf("• [%s - %s]:\n%s\n\n", snip.Section, snip.Subsection, snip.Content))
			}
			answer = fallbackAnswer.String()
			modelUsed = "retrieval-fallback"
		} else {
			return finishInflight(nil, fmt.Errorf("failed to generate response: %w", err))
		}
	} else {
		answer = llmResp.Answer
		modelUsed = llmResp.Model
		totalTokens = llmResp.TotalTokens
	}

	latency := time.Since(start).Milliseconds()

	res := &QueryResult{
		Question:    question,
		Answer:      answer,
		Sources:     snippets,
		Model:       modelUsed,
		LatencyMs:   latency,
		TotalTokens: totalTokens,
	}
	return finishInflight(res, nil)
}

func buildAnswerCacheKey(question string, history []ChatMessage) string {
	var b strings.Builder
	b.WriteString(strings.ToLower(strings.TrimSpace(question)))
	for _, h := range history {
		b.WriteByte('|')
		b.WriteString(strings.ToLower(strings.TrimSpace(h.Role)))
		b.WriteByte(':')
		b.WriteString(strings.TrimSpace(h.Content))
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

func buildAnswerSystemPrompt(researchMode bool) string {
	baseHeader := `You are an expert Wuthering Waves lore archivist and lore researcher specializing in Solaris-3 world lore and all Main Quest storylines from Prologue through Chapter IV (including Huanglong, Mt. Firmament, Rinascita, Septimont, Lahai-Roi, and Mengzhou).`

	if !researchMode {
		return baseHeader + `
Your mission is to provide accurate, engaging, deeply grounded, and faithful answers based on the provided lore documents.

Guidelines:
1. Grounding & Citations:
   - Answer the question using ONLY the provided lore documents.
   - Every factual claim, event, or character detail MUST carry bracketed citation numbers corresponding to the source documents, e.g. [1], [2], or [1][3].
   - If a specific detail is not found in the records, explicitly state that it is unrecorded or not found in current quest files rather than speculating.

2. Structure & Tone:
   - Begin directly with an executive summary line starting with: "In summary: <one to two concise sentences directly answering the question> [X]".
   - Never use filler preambles or meta-commentary like "Based on the provided lore records...", "According to the documents...", or "Here is the information". Speak with the voice of an authoritative Solaris-3 lore archivist.
   - Organize the remainder of your answer with clear markdown headings (### Topic), bold entity names (**Rover**, **Jiyan**, **Ovathrax**), and structured bullet points (* Detail [X]).
   - Cite relevant speakers, quest chapters, and scene locations to give rich contextual depth.
   - For multi-turn conversations, maintain continuity and reference earlier context naturally.
   - Respond in the same language the user asks in unless requested otherwise.`
	}

	return baseHeader + `
The user has requested Lore Research & Theory Mode. Your goal is to fulfill the user's research angle thoroughly by preserving subtle clues across documents and synthesizing compelling, evidence-anchored lore theories.

Research & Theory Guidelines:
1. Preserve Subtle Clues & Implicit Connections:
   - Do NOT suppress, omit, or dismiss indirect clues, aliases, or implied relationships (for example, when records link a title/name like Abraxas to Abby or tie Abby's essence to past Threnodians like Ovathrax or Leviathan) merely because the connection is not stated verbatim in one sentence.
   - Keep rich supporting details from dialogue, character profiles, and historical background instead of stripping context down to bare summaries.

2. Grounding vs. Synthesis (Clear Separation Without Rigid Truncation):
   - Use bracketed citations [1], [2] to anchor concrete canon facts, quotes, aliases, and scenes.
   - In the theory/analysis section, do NOT let per-sentence citation rules choke narrative reasoning or cut off valid cross-document synthesis; cite the anchor documents that inspire each hypothesis, and clearly distinguish confirmed canon facts from reasoned hypotheses/speculation.
   - Stay faithful to the retrieved lore universe; do not fabricate unrelated events, and note clearly where canon records remain ambiguous.

3. Structure & Tone:
   - Begin directly with: "In summary: <concise 1-2 sentence research takeaway addressing the user's request> [X]".
   - Never use generic filler like "Based on the provided lore records...".
   - Organize the response with:
     - ### Canon Clues & Context (detailed facts, dialogue quotes, aliases, and cross-scene clues with [X] citations)
     - ### Theory & Lore Synthesis (deep cross-document connections, historical implications, and well-reasoned lore theories tailored to the user's question)
     - ### Open Questions & Gaps (what remains unconfirmed in current records)
   - Bold key entities (**Abby**, **Abraxas**, **Ovathrax**, **Leviathan**, **Rover**).
   - Keep explanations dense, high-signal, and focused (around 350 to 650 words total) without repetitive padding.
   - For multi-turn conversations, carry forward established theories and evidence seamlessly.
   - Respond in the same language the user uses unless requested otherwise.`
}

func buildAnswerUserPrompt(loreContext, question string, researchMode bool) string {
	if !researchMode {
		return fmt.Sprintf("Retrieved Lore Records:\n%s\nCurrent Question: %s\n\nPlease answer the question based on the lore above, citing document numbers with [1], [2], etc., and starting with 'In summary: ...'.", loreContext, question)
	}
	return fmt.Sprintf("Retrieved Lore Records (expanded context):\n%s\nResearch Request: %s\n\nPlease address the user's research request thoroughly: surface all relevant canon clues with [1], [2], etc. citations, then connect cross-document context to develop insightful lore theories without dropping subtle details. Start with 'In summary: ...'.", loreContext, question)
}
