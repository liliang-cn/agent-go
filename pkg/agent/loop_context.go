// Context assembly for the loop — concept 4 of the seven.
//
// Everything the model sees before its own turn is built here: memory and RAG
// retrieval, task-scoped history filtering, the recent/older split, the skill
// reminder, and compaction. The loop (runtime.go) drives; this file decides
// what goes into the messages.

package agent

import (
	"context"
	"errors"
	"fmt"
	"github.com/liliang-cn/agent-go/v3/pkg/trace"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/liliang-cn/agent-go/v3/pkg/domain"
	"github.com/liliang-cn/agent-go/v3/pkg/memory"
	"github.com/liliang-cn/agent-go/v3/pkg/prompt"
	"github.com/liliang-cn/agent-go/v3/pkg/skills"
	"golang.org/x/sync/errgroup"
)

type prepareConversationOptions struct {
	includeIntent bool
	emitProgress  bool
	// dryRun assembles the same context without leaving any of it behind:
	// no memory query context remembered on the session, no RAG sources
	// collected on the service, no skill reminder marked as sent and no
	// skill tool activated for the session. It exists for Service.Preview,
	// which must show exactly what the first turn would receive and change
	// nothing by looking.
	dryRun bool
}

type preparedConversationContext struct {
	ragContext     string
	memoryContext  string
	skillReminder  *skillReminder
	memoryMemories []*domain.MemoryWithScore
	memoryLogic    string
	queryContext   domain.MemoryQueryContext
	summary        string
	messages       []domain.Message
	// turnContext is the part of messages sent for this turn only — the
	// clock, the relevant skills, recalled memory — between the history and
	// the goal. It is kept in the session with the goal, so the next turn
	// sends it again where it was and the provider's cached prefix holds.
	turnContext []domain.Message
}

func (s *Service) prepareConversationContext(ctx context.Context, goal string, session *Session, opts prepareConversationOptions) preparedConversationContext {
	prepared := preparedConversationContext{
		queryContext: s.resolveMemoryQueryContext(session),
	}
	if session != nil {
		if !opts.dryRun {
			s.rememberMemoryQueryContext(session, prepared.queryContext)
		}
		prepared.summary = resolveConversationSummary(session)
	}

	g, groupCtx := errgroup.WithContext(ctx)

	if s.ragProcessor != nil {
		g.Go(func() error {
			if opts.emitProgress {
				s.emitProgress("thinking", "🔍 Searching knowledge base...", 0, "")
			}
			ragDone := trace.Step(ctx, "memory", "rag")
			ragContext, err := s.performRAGQuery(groupCtx, goal, !opts.dryRun)
			ragDone(err)
			if err == nil {
				prepared.ragContext = ragContext
				if opts.emitProgress && ragContext != "" {
					s.emitProgress("tool_result", fmt.Sprintf("✓ Found %d relevant documents", countDocuments(ragContext)), 0, "")
				}
			}
			return nil
		})
	}

	if s.memory() == nil {
		memory.TraceNoInjection(ctx, "no memory service is configured")
	} else {
		g.Go(func() error {
			memDone := trace.Step(ctx, "memory", "recall")
			res, err := s.recallWithin(trace.WithPurpose(groupCtx, "memory-pick"), goal, prepared.queryContext)
			memDone(err)
			if errors.Is(err, errRecallTimeout) {
				// Answering now without memory beats answering late with it.
				s.logger.Warn("memory recall timed out; the turn goes ahead without it", slog.Duration("after", s.memoryRecallTimeout()))
				memory.TraceNoInjection(ctx, "memory recall timed out")
				return nil
			}
			if err != nil {
				memory.TraceNoInjection(ctx, "memory recall failed: "+err.Error())
				return err
			}
			prepared.memoryContext = res.context
			prepared.memoryMemories = res.memories
			prepared.memoryLogic = res.logic
			return nil
		})
	}

	if s.skillsService != nil {
		g.Go(func() error {
			skillsDone := trace.Step(ctx, "memory", "skills")
			prepared.skillReminder = s.buildRelevantSkillReminder(groupCtx, goal, session, opts.dryRun)
			skillsDone(nil)
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		s.logger.Warn("conversation context collection partial failure", slog.Any("error", err))
	}

	prepared.messages, prepared.turnContext = s.buildConversationMessages(session, goal, prepared.ragContext, prepared.memoryContext, prepared.skillReminder, prepared.summary, opts.dryRun)
	return prepared
}

// CompactMessages compacts the conversation history using LLM summarization.
// Returns a new message list with summarized content.
func (s *Service) CompactMessages(ctx context.Context, messages []domain.Message) ([]domain.Message, error) {
	if len(messages) == 0 {
		return messages, nil
	}
	discoveredTools := extractDiscoveredToolNames(messages, "")

	// Build conversation text for summarization (similar to CompactSession)
	var conversationText strings.Builder
	for _, msg := range messages {
		switch msg.Role {
		case "user":
			conversationText.WriteString(fmt.Sprintf("User: %s\n", stripDiscoveredToolsTag(msg.Content)))
		case "assistant":
			conversationText.WriteString(fmt.Sprintf("Responder: %s\n", msg.Content))
		}
	}

	// Get compact prompt template
	compactPrompt := s.promptManager.Get(prompt.LLMCompact)
	if compactPrompt == "" {
		compactPrompt = "You are a helpful assistant that summarizes long conversations. Your goal is to extract key points and important information from the conversation, keeping it concise but comprehensive."
	}

	// Build full prompt
	fullPrompt := fmt.Sprintf("%s\n\nConversation to summarize:\n%s\n\nPlease provide a concise summary of the key points:", compactPrompt, conversationText.String())

	// Generate summary using LLM
	call := trace.Model(ctx, "summary")
	summary, err := s.llmService.Generate(call.Context(ctx), fullPrompt, nil)
	call.End(nil, err)
	if err != nil {
		return nil, fmt.Errorf("compaction failed: %w", err)
	}

	// Rebuild messages with summary as the first user message
	compacted := []domain.Message{
		{Role: "user", Content: fmt.Sprintf("[Earlier conversation summarized: %s]", summary)},
	}
	if len(discoveredTools) > 0 {
		compacted = append(compacted, domain.Message{
			Role:    "user",
			Content: "<system-reminder>\n" + appendDiscoveredToolsSnapshot("", discoveredTools) + "\n</system-reminder>",
		})
	}

	// Add recent messages (last 2 to maintain context)
	if len(messages) > 2 {
		compacted = append(compacted, messages[len(messages)-2:]...)
	}

	return compacted, nil
}

func appendToolResultsAnalysisPrompt(messages []domain.Message) []domain.Message {
	return append(messages, domain.Message{
		Role:    "user",
		Content: toolResultsAnalysisPrompt,
	})
}

// buildConversationMessages constructs the next-turn user message and prepends prior session history when available.
func buildSkillReminderMessage(session *Session, reminder *skillReminder, dryRun bool) *domain.Message {
	if reminder == nil || strings.TrimSpace(reminder.Text) == "" {
		return nil
	}
	if !dryRun {
		markRelevantSkillsSent(session, reminder.Names)
	}
	return &domain.Message{
		Role:    "user",
		Content: "<system-reminder>\n" + strings.TrimSpace(reminder.Text) + "\n</system-reminder>",
		TaskID:  currentTaskID(session),
	}
}

func (s *Service) buildConversationMessages(session *Session, goal, ragContext, memoryContext string, skillReminder *skillReminder, summary string, dryRun bool) (messages, turnContext []domain.Message) {
	history := make([]domain.Message, 0)
	if session != nil {
		history = historyForTask(session.GetMessages(), currentTaskID(session))
	}

	window := stableHistoryWindow(history)
	messages = make([]domain.Message, 0, len(window)+5)
	// What changes every turn goes after the history, not before it. A
	// provider caches a prefix: the clock, the recalled memory and the
	// relevant skills at the top changed it on every turn, so the whole
	// history after them was written to the cache again each time and read
	// from it never. The summary of older turns changes only on compaction,
	// and it is about what came before, so it stays in front.
	if summaryMsg := buildConversationContextMessage(summary, "", ""); summaryMsg != nil {
		messages = append(messages, *summaryMsg)
	}
	messages = append(messages, window...)
	if userCtxMsg := buildUserContextMetaMessage(s.buildUserContext()); userCtxMsg != nil {
		turnContext = append(turnContext, *userCtxMsg)
	}
	if skillMsg := buildSkillReminderMessage(session, skillReminder, dryRun); skillMsg != nil {
		turnContext = append(turnContext, *skillMsg)
	}
	if contextMsg := buildConversationContextMessage("", memoryContext, ragContext); contextMsg != nil {
		turnContext = append(turnContext, *contextMsg)
	}
	messages = append(messages, turnContext...)
	messages = append(messages, withTaskID(domain.Message{Role: "user", Content: goal}, currentTaskID(session)))
	return messages, turnContext
}

func historyForTask(history []domain.Message, taskID string) []domain.Message {
	if strings.TrimSpace(taskID) == "" || len(history) == 0 {
		return history
	}
	filtered := make([]domain.Message, 0, len(history))
	for _, msg := range history {
		if strings.TrimSpace(msg.TaskID) == taskID {
			filtered = append(filtered, msg)
		}
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

// stableHistoryWindow is the part of the history a turn sends. It keeps at
// least the last recentConversationWindow+olderConversationLimit messages, as
// the window always did, but its start moves only in steps of
// historyWindowStep. A window that dropped the oldest message on every turn
// changed the request's prefix on every turn, so a long conversation was never
// read from the provider's cache; now every turn between two steps extends
// the request before it. A start that would land on a tool result moves on
// past it, so no result is sent without the call it answers.
func stableHistoryWindow(history []domain.Message) []domain.Message {
	keep := recentConversationWindow + olderConversationLimit
	if len(history) <= keep {
		return append([]domain.Message(nil), history...)
	}
	start := (len(history) - keep) / historyWindowStep * historyWindowStep
	for start < len(history) && history[start].Role == "tool" {
		start++
	}
	return append([]domain.Message(nil), history[start:]...)
}

func splitConversationHistory(history []domain.Message, recentWindow, olderLimit int) ([]domain.Message, []domain.Message) {
	if len(history) == 0 {
		return nil, nil
	}
	if recentWindow <= 0 {
		recentWindow = recentConversationWindow
	}
	if olderLimit < 0 {
		olderLimit = 0
	}

	if len(history) <= recentWindow {
		return nil, append([]domain.Message(nil), history...)
	}

	recentStart := len(history) - recentWindow
	recent := append([]domain.Message(nil), history[recentStart:]...)
	older := history[:recentStart]
	if olderLimit > 0 && len(older) > olderLimit {
		older = older[len(older)-olderLimit:]
	}
	return append([]domain.Message(nil), older...), recent
}

func buildConversationContextMessage(summary, memoryContext, ragContext string) *domain.Message {
	var sections []string

	if trimmed := strings.TrimSpace(summary); trimmed != "" {
		sections = append(sections, "--- Latest Summary / Key Info ---\n"+trimmed)
	}
	if trimmed := strings.TrimSpace(memoryContext); trimmed != "" {
		sections = append(sections, "--- Relevant Context From Memory ---\n"+trimmed)
	}
	if trimmed := strings.TrimSpace(ragContext); trimmed != "" {
		sections = append(sections, "--- Relevant Documents From Knowledge Base ---\n"+trimmed)
	}
	if len(sections) == 0 {
		return nil
	}

	content := strings.Join(sections, "\n\n") + "\n\nUse the context above when responding to the next user message."
	return &domain.Message{
		Role:    "user",
		Content: content,
		TaskID:  "",
	}
}

// appendToolRoundToMessages appends the assistant message and tool result
// messages. It is the one place a tool result becomes something the model
// reads, so it is where the uniform output cap applies; every cut it made is
// returned so the runtime can report it.
func (s *Service) appendToolRoundToMessages(messages []domain.Message, taskID string, result *domain.GenerationResult, toolResults []ToolExecutionResult) ([]domain.Message, []ToolOutputTruncation) {
	var cuts []ToolOutputTruncation
	limit := s.toolOutputCap()
	messages = append(messages, withTaskID(domain.Message{
		Role:             "assistant",
		Content:          result.Content,
		ReasoningContent: result.ReasoningContent,
		ToolCalls:        result.ToolCalls,
		ResponseID:       result.ID,
	}, taskID))
	for _, tr := range toolResults {
		res := tr.Result
		// Multimodal: a tool result carrying image data is split into an
		// image part (attached to a follow-up user message the model can
		// actually see) and a cleaned text result. No-op for text results.
		imageParts, res := extractToolImageParts(res)
		resStr := toolResultToString(res)
		if capped, cut, ok := s.capOrSpill(tr.ToolName, res, resStr, s.toolOutputCapFor(tr.ToolName, limit)); ok {
			resStr = capped
			cut.ToolName, cut.ToolCallID = tr.ToolName, tr.ToolCallID
			cuts = append(cuts, cut)
		}
		messages = append(messages, withTaskID(domain.Message{
			Role:       "tool",
			Content:    resStr,
			ToolCallID: tr.ToolCallID,
		}, taskID))
		// Vision: surface any image the tool produced as a follow-up user
		// message with an image part, since providers reject images in
		// tool-role messages. Only runs when WithVision is enabled and the
		// result actually carried an image.
		if len(imageParts) > 0 {
			parts := append([]domain.MessagePart{
				domain.TextPart("Image output from tool " + tr.ToolName + ":"),
			}, imageParts...)
			messages = append(messages, withTaskID(domain.Message{
				Role:  "user",
				Parts: parts,
			}, taskID))
		}
	}
	return messages, cuts
}

func (s *Service) buildRelevantSkillReminder(ctx context.Context, goal string, session *Session, dryRun bool) *skillReminder {
	if s == nil || s.skillsService == nil || strings.TrimSpace(goal) == "" {
		return nil
	}

	// Only skills that actually clear the relevance floor. Below it the match
	// is an incidental word overlap — "Check the weather in Chicago…" used to
	// resolve to a frontend design skill because its description ends "strict
	// pre-flight check". Naming that in a <skill-discovery> reminder is not
	// free: it spends context and invites the model to go and use it.
	scored, err := s.skillsService.ResolveForModelScored(
		ctx, goal, extractTouchedPathsForSkills(goal, session), s.skillMinScore())
	if err != nil || len(scored) == 0 {
		return nil
	}

	if len(scored) > 5 {
		scored = scored[:5]
	}
	skillsList := make([]*skills.Skill, 0, len(scored))
	for _, item := range scored {
		skillsList = append(skillsList, item.Skill)
	}

	sent := sentRelevantSkillNames(session)
	newNames := make([]string, 0, len(skillsList))
	for _, sk := range skillsList {
		if !slices.Contains(sent, sk.ID) {
			newNames = append(newNames, sk.ID)
		}
	}
	if len(newNames) == 0 {
		return nil
	}
	sessionID := ""
	if session != nil {
		sessionID = session.GetID()
	}
	currentNames := make([]string, 0, len(skillsList))
	for _, sk := range skillsList {
		currentNames = append(currentNames, sk.ID)
	}
	if sessionID != "" && !dryRun {
		s.rememberRelevantSkillsForSession(sessionID, currentNames)
	}
	if !dryRun {
		for _, name := range newNames {
			if sessionID != "" && s.toolRegistry != nil {
				s.toolRegistry.ActivateForSession(sessionID, "skill_"+name)
			}
		}
	}

	var sb strings.Builder
	sb.WriteString("<skill-discovery>\n")
	sb.WriteString("Skills relevant to your task:\n")
	for _, sk := range skillsList {
		if !slices.Contains(newNames, sk.ID) {
			continue
		}
		line := "- skill_" + sk.ID
		if strings.TrimSpace(sk.Description) != "" {
			line += ": " + strings.TrimSpace(sk.Description)
		}
		if strings.TrimSpace(sk.WhenToUse) != "" {
			line += " | use when: " + strings.TrimSpace(sk.WhenToUse)
		}
		if len(line) > 320 {
			line = line[:319] + "…"
		}
		sb.WriteString(line + "\n")
	}
	sb.WriteString("</skill-discovery>")
	text := strings.TrimSpace(sb.String())
	if text == "" {
		return nil
	}
	return &skillReminder{
		Names: newNames,
		All:   currentNames,
		Text:  text,
	}
}

func extractTouchedPathsForSkills(goal string, session *Session) []string {
	seen := make(map[string]struct{})
	add := func(candidate string) {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			return
		}
		candidate = strings.Trim(candidate, ".,!?;:()[]{}\"'")
		if candidate == "" {
			return
		}
		if strings.Contains(candidate, "/") || strings.Contains(candidate, ".") {
			seen[filepath.Clean(candidate)] = struct{}{}
		}
	}

	for _, token := range strings.Fields(goal) {
		add(token)
	}

	if session != nil {
		for _, msg := range session.GetLastNMessages(6) {
			for _, token := range strings.Fields(msg.Content) {
				add(token)
			}
		}
	}

	out := make([]string, 0, len(seen))
	for path := range seen {
		out = append(out, path)
	}
	slices.Sort(out)
	return out
}

func sentRelevantSkillNames(session *Session) []string {
	if session == nil {
		return nil
	}
	raw, ok := session.GetContext(sessionContextSentSkillReminders)
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return append([]string(nil), v...)
	case []interface{}:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	default:
		return nil
	}
}

func markRelevantSkillsSent(session *Session, names []string) {
	if session == nil || len(names) == 0 {
		return
	}
	existing := sentRelevantSkillNames(session)
	merged := append([]string(nil), existing...)
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || slices.Contains(merged, name) {
			continue
		}
		merged = append(merged, name)
	}
	slices.Sort(merged)
	session.SetContext(sessionContextSentSkillReminders, merged)
}

// performRAGQuery performs a RAG query to get relevant documents
func (s *Service) performRAGQuery(ctx context.Context, query string, collectSources bool) (string, error) {
	if s.ragProcessor == nil {
		return "", nil
	}

	// Use the RAG processor to query
	request := domain.QueryRequest{
		Query:        query,
		TopK:         5, // Get top 5 results
		Temperature:  0.3,
		ShowThinking: false,
		ShowSources:  true,
	}

	results, err := s.ragProcessor.Query(ctx, request)
	if err != nil {
		return "", err
	}

	// Format results as context
	if results.Answer == "" && len(results.Sources) == 0 {
		return "", nil
	}

	// Collect sources for final result (deduplicated)
	if collectSources {
		s.addRAGSources(results.Sources)
	}

	var context strings.Builder
	context.WriteString("## Relevant Documents\n\n")

	// Add answer if available
	if results.Answer != "" {
		context.WriteString(fmt.Sprintf("**Answer:** %s\n\n", results.Answer))
	}

	// Add sources
	for i, source := range results.Sources {
		context.WriteString(fmt.Sprintf("### Document %d\n", i+1))
		if source.DocumentID != "" {
			context.WriteString(fmt.Sprintf("**Source:** %s\n", source.DocumentID))
		}
		if source.Score > 0 {
			context.WriteString(fmt.Sprintf("**Score:** %.2f\n", source.Score))
		}
		if source.Content != "" {
			context.WriteString(fmt.Sprintf("**Content:** %s\n", source.Content))
		}
		context.WriteString("\n---\n\n")
	}

	return context.String(), nil
}

// countDocuments counts the number of documents in RAG context
func countDocuments(ragContext string) int {
	if ragContext == "" {
		return 0
	}
	// Count "### Document" occurrences
	count := strings.Count(ragContext, "### Document")
	return count
}

const (
	recentConversationWindow  = 6
	historyWindowStep         = 40
	olderConversationLimit    = 12
	toolResultsAnalysisPrompt = "Analyze the tool results above. If you have fulfilled the user's request, provide your final answer and call task_complete. If a concrete blocker prevents completion, call task_blocked. Otherwise continue executing directly with the available tools."
)
