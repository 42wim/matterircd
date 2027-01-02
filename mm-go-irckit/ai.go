//go:build !noai

package irckit

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/42wim/matterircd/ai"
	"github.com/42wim/matterircd/bridge"
	"github.com/42wim/matterircd/config"
	"github.com/42wim/matterircd/utils"
	"github.com/sorcix/irc"
)

const (
	maxSummarizeDuration        = 30 * 24 * time.Hour
	maxSummarizeTranscriptBytes = 256 * 1024
	summarizeThinkingAuto       = "auto"
)

type summarizeQuery struct {
	Count    int
	MaxCount int
	Since    int64

	Provider string
	Model    string
	Thinking string
}

func (u *User) isBareSummarizePostID(target string) bool {
	if strings.HasPrefix(target, "#") || strings.HasPrefix(target, "@") {
		return false
	}

	if len(target) == 26 {
		return true
	}

	br := u.currentBridge()
	if br == nil {
		return false
	}

	proto := br.Protocol()
	_, hasResolver := br.(bridge.PostIDResolver)

	return (hasResolver || proto == serviceSlack || proto == serviceMsTeams || proto == serviceGoogleChat) && br.NormalizePostID(target) != ""
}

func summarizeEventCreateAt(ev *bridge.Event) int64 {
	if ev == nil {
		return 0
	}

	switch e := ev.Data.(type) {
	case *bridge.ChannelMessageEvent:
		return e.CreateAt
	case *bridge.DirectMessageEvent:
		return e.CreateAt
	default:
		return 0
	}
}

func capSummarizeThreadEvents(events []*bridge.Event, query summarizeQuery) []*bridge.Event {
	if len(events) == 0 {
		return events
	}

	if query.Since > 0 {
		filtered := make([]*bridge.Event, 0, len(events))
		for i, ev := range events {
			ts := summarizeEventCreateAt(ev)
			if i == 0 || ts == 0 || ts >= query.Since {
				filtered = append(filtered, ev)
			}
		}

		events = filtered
	}

	limit := query.Count
	if limit <= 0 {
		limit = query.MaxCount
	}

	if query.MaxCount > 0 && limit > query.MaxCount {
		limit = query.MaxCount
	}

	if limit <= 0 || len(events) <= limit {
		return events
	}

	if limit == 1 {
		return events[len(events)-1:]
	}

	// Preserve the thread root alongside the most recent replies.
	capped := make([]*bridge.Event, 0, limit)
	capped = append(capped, events[0])
	capped = append(capped, events[len(events)-(limit-1):]...)

	return capped
}

func (u *User) getSummarizeThreadEvents(ctx context.Context, br bridge.Bridger, postID string, query summarizeQuery) (string, []*bridge.Event, error) {
	resolved, err := resolveBridgePostID(u, "", postID)
	if err != nil {
		return "", nil, err
	}

	if resolved != "" {
		postID = resolved
	}

	events := br.GetPostThread(ctx, postID)
	if len(events) == 0 {
		return "", nil, fmt.Errorf("thread '@@%s' not found", displayPostID(postID))
	}

	return "thread " + displayPostID(postID), capSummarizeThreadEvents(events, query), nil
}

func (u *User) getSummarizeChannelEvents(ctx context.Context, br bridge.Bridger, channelID string, query summarizeQuery) []*bridge.Event {
	if query.Since > 0 {
		events := br.GetPostsSince(ctx, channelID, query.Since)
		if query.MaxCount > 0 && len(events) > query.MaxCount {
			events = events[len(events)-query.MaxCount:]
		}

		return events
	}

	return br.GetPosts(ctx, channelID, query.Count)
}

func (u *User) resolveBareSummarizePostID(ctx context.Context, br bridge.Bridger, target string, query summarizeQuery) (string, []*bridge.Event, bool, error) {
	resolved, err := u.resolveShortID("", target)
	if err != nil {
		return "", nil, true, err
	}

	if resolved != "" {
		label, events, threadErr := u.getSummarizeThreadEvents(ctx, br, resolved, query)
		return label, events, true, threadErr
	}

	if u.isBareSummarizePostID(target) {
		label, events, threadErr := u.getSummarizeThreadEvents(ctx, br, target, query)
		return label, events, true, threadErr
	}

	return "", nil, false, nil
}

func (u *User) resolveKnownUserDMChannel(ctx context.Context, br bridge.Bridger, userName string) (*bridge.ChannelInfo, bool) {
	dmUser, exists := u.Srv.HasUser(userName)
	if !exists || (!dmUser.Ghost && dmUser != u) || isServiceUser(dmUser) {
		return nil, false
	}

	dmUserID := dmUser.getUser()

	dmChannelID := br.GetDMChannelID(ctx, dmUserID)
	if dmChannelID == "" {
		var teamID string
		if me := br.GetMe(); me != nil {
			teamID = me.TeamID
		}

		dmName := br.GetDMChannelName(u.getUser(), dmUserID)
		dmChannelID = br.GetChannelID(ctx, dmName, teamID)
	}

	if dmChannelID == "" {
		return nil, false
	}

	brchannel, err := br.GetChannel(ctx, dmChannelID)
	if err != nil || brchannel == nil {
		return nil, false
	}

	return brchannel, true
}

func (u *User) resolveSummarizeDMChannel(ctx context.Context, br bridge.Bridger, userName string, explicitDM bool) (*bridge.ChannelInfo, bool) {
	if brchannel, ok := u.resolveKnownUserDMChannel(ctx, br, userName); ok {
		return brchannel, true
	}

	channelID := br.GetChannelID(ctx, userName, "")
	if channelID == "" {
		return nil, false
	}

	brchannel, err := br.GetChannel(ctx, channelID)
	if err != nil || brchannel == nil {
		return nil, false
	}

	if explicitDM && !brchannel.DM && !br.IsDMChannelName(brchannel.Name) {
		return nil, false
	}

	return brchannel, true
}

func (u *User) resolveSummarizeChannelTarget(ctx context.Context, br bridge.Bridger, target, channelName string, query summarizeQuery) (string, []*bridge.Event, error) {
	var teamID string
	if me := br.GetMe(); me != nil {
		teamID = me.TeamID
	}

	// Preserve the leading '#' so bridges skip DM user fallbacks.
	channelID := br.GetChannelID(ctx, target, teamID)
	if channelID == "" {
		return "", nil, fmt.Errorf("channel '#%s' not found", channelName)
	}

	brchannel, err := br.GetChannel(ctx, channelID)
	if err != nil || brchannel == nil || brchannel.DM || br.IsDMChannelName(brchannel.Name) {
		return "", nil, fmt.Errorf("channel '#%s' not found", channelName)
	}

	return "#" + channelName, u.getSummarizeChannelEvents(ctx, br, brchannel.ID, query), nil
}

func (u *User) getSummarizeEvents(target string, query summarizeQuery) (string, []*bridge.Event, error) {
	br := u.currentBridge()
	if br == nil {
		return "", nil, errors.New("not logged in")
	}

	return u.getSummarizeEventsFor(u.sessionContext(), br, target, query)
}

func (u *User) getSummarizeEventsFor(ctx context.Context, br bridge.Bridger, target string, query summarizeQuery) (string, []*bridge.Event, error) {
	if br == nil {
		return "", nil, errors.New("not logged in")
	}

	target = strings.TrimSpace(target)

	// Post / Thread ID (@@<id>)
	if postID, isThread := strings.CutPrefix(target, "@@"); isThread {
		return u.getSummarizeThreadEvents(ctx, br, postID, query)
	}

	// Channel (#...)
	if channelName, ok := strings.CutPrefix(target, "#"); ok {
		return u.resolveSummarizeChannelTarget(ctx, br, target, channelName, query)
	}

	explicitDM := strings.HasPrefix(target, "@")
	if !explicitDM {
		if strings.HasPrefix(target, "$") || strings.HasSuffix(target, "…") {
			return u.getSummarizeThreadEvents(ctx, br, target, query)
		}

		if exactID := u.lookupExactShortID("", target); exactID != "" {
			return u.getSummarizeThreadEvents(ctx, br, exactID, query)
		}
	}

	// Direct Message (user or @user) or bare channel name
	userName := strings.TrimPrefix(target, "@")

	if brchannel, ok := u.resolveSummarizeDMChannel(ctx, br, userName, explicitDM); ok {
		label := "@" + userName
		if !explicitDM && !brchannel.DM && !br.IsDMChannelName(brchannel.Name) {
			label = "#" + cmp.Or(brchannel.Name, userName)
		}

		return label, u.getSummarizeChannelEvents(ctx, br, brchannel.ID, query), nil
	}

	if !explicitDM {
		label, events, matched, err := u.resolveBareSummarizePostID(ctx, br, target, query)
		if matched {
			return label, events, err
		}
	}

	return "", nil, fmt.Errorf("user '@%s' not found", userName)
}

func parseSummarizeAIProvider(arg string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case ai.AIClaudeProvider, ai.AIAnthropicProvider:
		return ai.AIClaudeProvider, true
	case ai.AICopilotProvider, ai.AIGitHubProvider:
		return ai.AICopilotProvider, true
	case ai.AIGeminiProvider, ai.AIGoogleProvider:
		return ai.AIGeminiProvider, true
	case ai.AIXAIProvider, ai.AIGrokProvider:
		return ai.AIXAIProvider, true
	case ai.AIMuseProvider, ai.AIMetaProvider:
		return ai.AIMuseProvider, true
	case ai.AIOpenAIProvider, ai.AIOpenRouterProvider, ai.AIDeepSeekProvider, ai.AIHetznerProvider, ai.AIOllamaProvider, ai.AILocalProvider, ai.AIvLLMProvider:
		return strings.ToLower(strings.TrimSpace(arg)), true
	default:
		return "", false
	}
}

func parseSummarizeAIThinkingMode(arg string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(arg)) {
	case "off", "none": //nolint:goconst
		return "off", true
	case "low":
		return "low", true
	case "medium", "med":
		return "medium", true
	case "high":
		return "high", true
	case summarizeThinkingAuto:
		return summarizeThinkingAuto, true
	default:
		return "", false
	}
}

const invalidSummarizeOptionMsg = "invalid option: expected post count (e.g. 50), duration (e.g. 24h, 7d), thinking mode (off, low, medium, high), provider (claude, copilot, deepseek, gemini, muse, openai, openrouter, xai), or model (e.g. gemini-4-hydrogen)"

func hasNonEmptyPrefix(s, prefix string) bool {
	return strings.HasPrefix(s, prefix) && len(s) > len(prefix)
}

func inferSummarizeAIProviderFromModel(model string) (string, bool) {
	m := strings.ToLower(strings.TrimSpace(model))

	switch {
	case hasNonEmptyPrefix(m, "gemini-"),
		hasNonEmptyPrefix(m, "models/gemini-"),
		hasNonEmptyPrefix(m, "publishers/google/models/gemini-"):
		return ai.AIGeminiProvider, true
	case hasNonEmptyPrefix(m, "claude-"):
		return ai.AIClaudeProvider, true
	case hasNonEmptyPrefix(m, "deepseek-"):
		return ai.AIDeepSeekProvider, true
	case hasNonEmptyPrefix(m, "grok-"):
		return ai.AIXAIProvider, true
	case hasNonEmptyPrefix(m, "muse-"):
		return ai.AIMuseProvider, true
	default:
		return "", false
	}
}

func isValidSummarizeModelByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
		c == '.' || c == '_' || c == '-' || c == '/' || c == ':'
}

func isValidSummarizeModel(model string) bool {
	if model == "" || len(model) > 128 || strings.HasPrefix(model, "/") || strings.HasSuffix(model, "/") || strings.Contains(model, "//") || strings.Contains(model, "..") {
		return false
	}

	for i := range len(model) {
		if !isValidSummarizeModelByte(model[i]) {
			return false
		}
	}

	return true
}

//nolint:funlen,gocyclo,gocognit
func parseSummarizeLimit(extraArgs []string, defaultLimit, maxLimit int) (summarizeQuery, error) {
	if maxLimit <= 0 {
		maxLimit = 100
	}

	if defaultLimit <= 0 {
		defaultLimit = 30
	}

	defaultLimit = min(defaultLimit, maxLimit)

	query := summarizeQuery{Count: defaultLimit, MaxCount: maxLimit}
	hasLimit := false

	for _, arg := range extraArgs {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			continue
		}

		if provider, ok := parseSummarizeAIProvider(arg); ok {
			if query.Provider != "" {
				return summarizeQuery{}, errors.New("provider specified more than once")
			}

			query.Provider = provider

			continue
		}

		if mode, ok := parseSummarizeAIThinkingMode(arg); ok {
			if query.Thinking != "" {
				return summarizeQuery{}, errors.New("thinking mode specified more than once")
			}

			query.Thinking = mode

			continue
		}

		// Try parsing as a time duration (e.g. 24h, 30m, 7d, 2w)
		d, err := utils.ParseDuration(arg)
		if err == nil {
			if hasLimit {
				return summarizeQuery{}, errors.New("limit or duration specified more than once")
			}

			if d <= 0 {
				return summarizeQuery{}, errors.New("duration must be positive")
			}

			if d > maxSummarizeDuration {
				d = maxSummarizeDuration
			}

			query.Since = time.Now().Add(-d).UnixMilli()
			query.Count = 0
			hasLimit = true

			continue
		}

		// Try parsing as an integer count (e.g. 50)
		val, err := strconv.Atoi(arg)
		if err == nil {
			if val <= 0 {
				return summarizeQuery{}, errors.New("post count must be positive")
			}

			if hasLimit {
				return summarizeQuery{}, errors.New("limit or duration specified more than once")
			}

			if val > maxLimit {
				val = maxLimit
			}

			query.Count = val
			hasLimit = true

			continue
		}

		if !isValidSummarizeModel(arg) {
			return summarizeQuery{}, errors.New(invalidSummarizeOptionMsg)
		}

		if query.Model != "" {
			if query.Provider == "" {
				if _, ok := inferSummarizeAIProviderFromModel(query.Model); !ok {
					return summarizeQuery{}, errors.New(invalidSummarizeOptionMsg)
				}
			}

			return summarizeQuery{}, errors.New("model specified more than once")
		}

		query.Model = arg
	}

	if query.Model != "" && query.Provider == "" {
		provider, ok := inferSummarizeAIProviderFromModel(query.Model)
		if !ok {
			return summarizeQuery{}, errors.New(invalidSummarizeOptionMsg)
		}

		query.Provider = provider
	}

	return query, nil
}

//nolint:funlen,gocognit,gocyclo
func summarize(u *User, toUser *User, args []string, service string) {
	cfg := u.cfg.Current().AI
	if !cfg.Enabled {
		u.MsgUser(toUser, "AI summarization is not enabled.")

		return
	}

	if len(args) == 0 || len(args) > 5 || (len(args) == 1 && strings.EqualFold(strings.TrimSpace(args[0]), "help")) {
		u.MsgUser(toUser, "Usage: SUMMARIZE <#channel | user | @@thread_id> [post_count | duration] [thinking] [provider [model] | model]")
		u.MsgUser(toUser, "e.g. SUMMARIZE #dev 50, SUMMARIZE #dev 24h gemini high, SUMMARIZE #dev 1h gemini hydrogen, SUMMARIZE #dev 1h gemini-4-hydrogen, SUMMARIZE @@q3kz9... openai")

		return
	}

	query, err := parseSummarizeLimit(args[1:], cfg.DefaultPostLimit, cfg.MaxPostLimit)
	if err != nil {
		u.MsgUser(toUser, err.Error())

		return
	}

	provider := strings.TrimSpace(query.Provider)
	if provider == "" {
		provider = strings.TrimSpace(cfg.Provider)
	}

	if provider == "" {
		provider = ai.AIGeminiProvider
	}

	defaultModel := cfg.GetModel(provider)

	model := defaultModel
	if query.Model != "" {
		model = query.Model
	}

	br := u.currentBridge()
	if br == nil {
		u.MsgUser(toUser, "Not logged in.")
		return
	}

	sessionCtx := u.sessionContext()

	token := cfg.GetToken(provider)

	var (
		aiClient ai.Summarizer
		project  = cfg.Project
	)

	switch strings.ToLower(provider) {
	case ai.AIClaudeProvider, ai.AIAnthropicProvider:
		if token == "" {
			u.MsgUser(toUser, "Claude AI is not configured (missing token).")

			return
		}

		baseURL := cfg.GetBaseURL(provider)

		aiClient, err = ai.NewClaudeClient(token, baseURL, model)
		if err != nil {
			u.MsgUser(toUser, fmt.Sprintf("Failed to initialize Claude client: %v", err))

			return
		}
	case ai.AICopilotProvider, ai.AIGitHubProvider:
		if token == "" {
			u.MsgUser(toUser, "Copilot AI is not configured (missing token).")

			return
		}

		aiClient, err = ai.NewCopilotClient(token, model)
		if err != nil {
			u.MsgUser(toUser, fmt.Sprintf("Failed to initialize Copilot AI: %v", err))

			return
		}
	case ai.AIOpenRouterProvider:
		if token == "" {
			u.MsgUser(toUser, "OpenRouter AI is not configured (missing token).")

			return
		}

		baseURL := cfg.GetBaseURL(provider)

		aiClient, err = ai.NewOpenRouterClient(token, baseURL, model)
		if err != nil {
			u.MsgUser(toUser, fmt.Sprintf("Failed to initialize OpenRouter client: %v", err))

			return
		}
	case ai.AIOpenAIProvider, ai.AIDeepSeekProvider, ai.AIXAIProvider, ai.AIGrokProvider, ai.AIMuseProvider, ai.AIMetaProvider, ai.AIHetznerProvider, ai.AIOllamaProvider, ai.AILocalProvider, ai.AIvLLMProvider:
		baseURL := cfg.GetBaseURL(provider)
		if baseURL == "" {
			u.MsgUser(toUser, fmt.Sprintf("%s AI is not configured (missing url).", provider))

			return
		}

		if token == "" && ai.RequiresOpenAIToken(baseURL) {
			u.MsgUser(toUser, fmt.Sprintf("%s AI is not configured (missing token).", provider))

			return
		}

		aiClient, err = ai.NewOpenAIClient(token, baseURL, model)
		if err != nil {
			u.MsgUser(toUser, fmt.Sprintf("Failed to initialize OpenAI client: %v", err))

			return
		}
	case ai.AIGeminiProvider, ai.AIGoogleProvider:
		switch {
		case cfg.ServiceAccountFile != "":
			geminiClient, err := ai.NewGeminiClient(sessionCtx, cfg.ServiceAccountFile, cfg.Project, cfg.Location, model)
			if err != nil {
				if u.isSessionStale(br, sessionCtx) {
					return
				}

				u.MsgUser(toUser, fmt.Sprintf("Failed to initialize Gemini AI: %v", err))

				return
			}

			project = geminiClient.Project()
			aiClient = geminiClient
		case token != "":
			baseURL := cfg.GetBaseURL(provider)

			geminiClient, err := ai.NewGeminiAPIKeyClient(token, baseURL, model)
			if err != nil {
				u.MsgUser(toUser, fmt.Sprintf("Failed to initialize Gemini AI: %v", err))

				return
			}

			aiClient = geminiClient
		default:
			u.MsgUser(toUser, "Gemini AI is not configured (missing service_account_file or token).")

			return
		}
	default:
		u.MsgUser(toUser, fmt.Sprintf("Unknown AI provider %q.", provider))

		return
	}

	if u.isSessionStale(br, sessionCtx) {
		return
	}

	contextLabel, events, err := u.getSummarizeEventsFor(sessionCtx, br, args[0], query)
	if u.isSessionStale(br, sessionCtx) {
		return
	}

	if err != nil {
		u.MsgUser(toUser, err.Error())

		return
	}

	if len(events) == 0 {
		u.MsgUser(toUser, "No messages found to summarize.")

		return
	}

	if geminiClient, ok := aiClient.(*ai.GeminiClient); ok {
		model = geminiClient.ResolveModel(sessionCtx, defaultModel)
		if u.isSessionStale(br, sessionCtx) {
			return
		}
	}

	fmtCfg := br.FormatterConfig()

	ellipsis := "..."
	if fmtCfg.Unicode {
		ellipsis = "…"
	}

	thinkingStr := ""
	if query.Thinking != "" && query.Thinking != "off" && query.Thinking != "none" {
		thinkingStr = ", thinking: " + query.Thinking
	}

	transcript, includedCount := u.buildSummarizeTranscript(events, maxSummarizeTranscriptBytes)
	if transcript == "" {
		u.MsgUser(toUser, "No messages found to summarize.")

		return
	}

	u.MsgUser(toUser, fmt.Sprintf("Fetching messages for %s and generating summary (provider: %s, model: %s%s) %s", contextLabel, provider, model, thinkingStr, ellipsis))

	extraInstructions := ""
	if trimmed := strings.TrimSpace(cfg.Prompt); trimmed != "" {
		extraInstructions = trimmed + " "
	}

	prompt := fmt.Sprintf(
		"You are an assistant summarizing chat history for an IRC client. "+
			"Summarize the following %s conversation. "+
			"%sHighlight decisions, action items, and main points. Prefix users with '@'. "+
			"Do not include a title or Markdown tables.\n\n"+
			"[TRANSCRIPT]\n%s[/TRANSCRIPT]\n",
		contextLabel, extraInstructions, transcript,
	)

	thinking := query.Thinking
	if thinking == "" {
		thinking = summarizeThinkingAuto
	}

	nick := u.getNick()
	redactLevel := u.redactLogLevel()
	logContextLabel := u.redactAIContextLabelForLog(redactLevel, contextLabel)
	logNick := u.redactLogUserNick(redactLevel, nick)
	logModel := config.RedactLogAIModel(redactLevel, model)

	switch strings.ToLower(provider) {
	case ai.AIClaudeProvider, ai.AIAnthropicProvider:
		baseURL := config.RedactLogURLHost(redactLevel, ai.SanitizeURL(cfg.GetBaseURL(provider)))

		logger.Infof("AI summarization for %s requested by %s (provider: %s, model: %s, thinking: %s, url: %s)", logContextLabel, logNick, provider, logModel, thinking, baseURL)
	case ai.AICopilotProvider, ai.AIGitHubProvider:
		logger.Infof("AI summarization for %s requested by %s (provider: %s, model: %s, thinking: %s)", logContextLabel, logNick, provider, logModel, thinking)
	case ai.AIOpenAIProvider, ai.AIOpenRouterProvider, ai.AIDeepSeekProvider, ai.AIXAIProvider, ai.AIGrokProvider, ai.AIMuseProvider, ai.AIMetaProvider, ai.AIHetznerProvider, ai.AIOllamaProvider, ai.AILocalProvider, ai.AIvLLMProvider:
		baseURL := config.RedactLogURLHost(redactLevel, ai.SanitizeURL(cfg.GetBaseURL(provider)))

		logger.Infof("AI summarization for %s requested by %s (provider: %s, model: %s, thinking: %s, url: %s)", logContextLabel, logNick, provider, logModel, thinking, baseURL)
	case ai.AIGeminiProvider, ai.AIGoogleProvider:
		if cfg.ServiceAccountFile == "" {
			baseURL := config.RedactLogURLHost(redactLevel, ai.SanitizeURL(cfg.GetBaseURL(provider)))

			logger.Infof("AI summarization for %s requested by %s (provider: %s, model: %s, thinking: %s, url: %s)", logContextLabel, logNick, provider, logModel, thinking, baseURL)

			break
		}

		region := cfg.Location
		if region == "" {
			region = "global"
		}

		logger.Infof(
			"AI summarization for %s requested by %s (provider: %s, model: %s, thinking: %s, project: %s, region: %s)",
			logContextLabel, logNick, provider, logModel, thinking, config.RedactLogTeam(redactLevel, project), region,
		)
	}

	startTime := time.Now()

	summaryResult, err := aiClient.Summarize(sessionCtx, prompt, query.Thinking)
	if u.isSessionStale(br, sessionCtx) {
		return
	}

	if err != nil {
		endLevel := u.redactLogLevel()

		logger.Warnf("AI summarization failed for %s requested by %s: %v", u.redactAIContextLabelForLog(endLevel, contextLabel), u.redactLogUserNick(endLevel, nick), u.redactErrForLog(err))
		u.MsgUser(toUser, fmt.Sprintf("Summarization failed: %v", err))

		return
	}

	duration := time.Since(startTime)

	heading := "Summary for " + contextLabel
	headingLen := 4 + len(heading) + 4

	u.MsgUser(toUser, "=== \x02\x1d"+heading+"\x1d\x02 ===")

	blockQuoteChar, codeBlockPrefix := u.getMarkdownBlockCodePrefixFor(br)

	opts := utils.ProcessMessageOpts{
		DisableMarkdown:    fmtCfg.DisableMarkdown,
		DisableEmoji:       fmtCfg.DisableEmoji,
		SyntaxHighlighting: fmtCfg.SyntaxHighlighting,
		CodeBlockPrefix:    codeBlockPrefix,
		CodeBlockSeparator: fmtCfg.CodeBlockSeparator,
		BlockquoteChar:     blockQuoteChar,
		InlineCodeChar:     fmtCfg.MarkdownInlineCode,
		LinkText:           fmtCfg.MarkdownLinkText,
		LinkURL:            fmtCfg.MarkdownLinkURL,
		Unicode:            fmtCfg.Unicode,
		PreserveNewLines:   fmtCfg.PreserveNewLines,
	}

	hardLineSplit := u.cfg.Current().HardLineSplit

	wrapLimit := u.maxLineLength()
	if hardLineSplit && toUser != nil {
		wrapLimit = max(min(wrapLimit, wireTextBudget(toUser.Prefix(), irc.PRIVMSG, u.getNick(), wrapLimit)), 1)
	}

	summaryText := utils.WrapMessage(summaryResult.Content, wrapLimit, hardLineSplit)

	utils.ProcessMessageText(summaryText, opts, func(line string) {
		trimmed := strings.TrimRight(line, " \r\t")
		if trimmed == "" {
			return
		}

		if hardLineSplit && len(trimmed) > wrapLimit {
			for sub := range strings.SplitSeq(utils.WrapMessage(trimmed, wrapLimit, true), "\n") {
				if sub != "" {
					u.MsgUser(toUser, sub)
				}
			}

			return
		}

		u.MsgUser(toUser, trimmed)
	})

	u.MsgUser(toUser, strings.Repeat("=", headingLen))

	stats := formatSummarizeStats(includedCount, len(transcript), model, summaryResult, duration)
	u.MsgUser(toUser, stats)

	endLevel := u.redactLogLevel()
	logStats := stats

	if endLevel.RedactChannels() && summaryResult != nil {
		resolvedModel := strings.TrimSpace(summaryResult.Model)
		if resolvedModel != "" && !strings.EqualFold(resolvedModel, model) {
			if redactedModel := config.RedactLogAIModel(endLevel, resolvedModel); redactedModel != resolvedModel {
				redactedRes := *summaryResult
				redactedRes.Model = redactedModel
				logStats = formatSummarizeStats(includedCount, len(transcript), config.RedactLogAIModel(endLevel, model), &redactedRes, duration)
			}
		}
	}

	logger.Infof("AI summarization completed for %s requested by %s %s", u.redactAIContextLabelForLog(endLevel, contextLabel), u.redactLogUserNick(endLevel, nick), logStats)
}

func (u *User) formatSummarizeLine(event *bridge.Event) (string, bool) {
	if event == nil {
		return "", false
	}

	switch e := event.Data.(type) {
	case *bridge.ChannelMessageEvent:
		if e.Sender != nil && strings.TrimSpace(e.Text) != "" {
			return u.sanitizeUserNick(e.Sender) + ": " + e.Text + "\n", true
		}
	case *bridge.DirectMessageEvent:
		if e.Sender != nil && strings.TrimSpace(e.Text) != "" {
			return u.sanitizeUserNick(e.Sender) + ": " + e.Text + "\n", true
		}
	}

	return "", false
}

// buildSummarizeTranscript keeps the most recent messages that fit within maxBytes.
func (u *User) buildSummarizeTranscript(events []*bridge.Event, maxBytes int) (string, int) {
	lines := make([]string, 0, len(events))
	for _, ev := range events {
		if line, ok := u.formatSummarizeLine(ev); ok {
			lines = append(lines, line)
		}
	}

	if len(lines) == 0 {
		return "", 0
	}

	start := len(lines)
	total := 0

	for i, line := range slices.Backward(lines) {
		if maxBytes > 0 && total+len(line) > maxBytes {
			break
		}

		total += len(line)
		start = i
	}

	// If even the newest single message exceeds maxBytes, truncate it cleanly.
	if start == len(lines) {
		newest := lines[len(lines)-1]
		if maxBytes > 0 && len(newest) > maxBytes {
			if maxBytes == 1 {
				return "\n", 1
			}

			newest = truncateUTF8(newest, maxBytes-1, "") + "\n"
		}

		return newest, 1
	}

	var b strings.Builder

	b.Grow(total)

	for _, line := range lines[start:] {
		b.WriteString(line)
	}

	return b.String(), len(lines) - start
}

func formatSummarizeStats(postCount, contentBytes int, requestedModel string, result *ai.SummaryResult, duration time.Duration) string {
	var parts []string

	postStr := fmt.Sprintf("%d posts", postCount)
	if postCount == 1 {
		postStr = "1 post"
	}

	var sizeStr string
	if contentBytes < 1024 {
		sizeStr = fmt.Sprintf("%d B", contentBytes)
	} else {
		sizeStr = fmt.Sprintf("%.1f KB", float64(contentBytes)/1024.0)
	}

	parts = append(parts, postStr+", "+sizeStr)

	if result != nil {
		resolvedModel := strings.TrimSpace(result.Model)
		if resolvedModel != "" && !strings.EqualFold(resolvedModel, requestedModel) {
			parts = append(parts, "Model: "+resolvedModel)
		}

		if result.Usage.TotalTokens > 0 || result.Usage.PromptTokens > 0 || result.Usage.CompletionTokens > 0 {
			parts = append(parts, formatTokenUsage(result.Usage))
		}

		if result.Usage.Cost > 0 {
			parts = append(parts, "Cost: "+formatSummarizeCost(result.Usage.Cost))
		}
	}

	parts = append(parts, fmt.Sprintf("%.1fs", duration.Seconds()))

	return fmt.Sprintf("[%s]", strings.Join(parts, " | "))
}

func formatSummarizeCost(cost float64) string {
	switch {
	case cost < 0.000001:
		return "<$0.000001"
	case cost < 0.0001:
		return fmt.Sprintf("$%.6f", cost)
	case cost < 0.01:
		return fmt.Sprintf("$%.5f", cost)
	default:
		return fmt.Sprintf("$%.4f", cost)
	}
}

func formatTokenUsage(usage ai.Usage) string {
	if usage.PromptTokens == 0 && usage.CompletionTokens == 0 {
		return fmt.Sprintf("Tokens: %s total", formatTokenNumber(usage.TotalTokens))
	}

	cacheHit := max(usage.CacheHitTokens, 0)

	cacheMiss := usage.CacheMissTokens
	if cacheMiss == 0 && usage.PromptTokens > cacheHit {
		cacheMiss = usage.PromptTokens - cacheHit
	}

	inputStr := fmt.Sprintf("%s input (%s cache hit, %s cache miss)",
		formatTokenNumber(usage.PromptTokens),
		formatTokenNumber(cacheHit),
		formatTokenNumber(cacheMiss),
	)

	outputStr := fmt.Sprintf("%s output", formatTokenNumber(usage.CompletionTokens))
	if usage.ReasoningTokens > 0 {
		outputStr = fmt.Sprintf("%s output (thinking: %s)",
			formatTokenNumber(usage.CompletionTokens),
			formatTokenNumber(usage.ReasoningTokens),
		)
	}

	return fmt.Sprintf("Tokens: %s + %s = %s total",
		inputStr,
		outputStr,
		formatTokenNumber(usage.TotalTokens),
	)
}

func formatTokenNumber(n int) string {
	neg := n < 0

	s := strconv.FormatInt(int64(n), 10)
	if neg {
		s = s[1:]
	}

	if len(s) <= 3 {
		if neg {
			return "-" + s
		}

		return s
	}

	var b strings.Builder

	if neg {
		b.WriteByte('-')
	}

	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}

	for i := rem; i < len(s); i += 3 {
		if i > 0 {
			b.WriteByte(',')
		}

		b.WriteString(s[i : i+3])
	}

	return b.String()
}
