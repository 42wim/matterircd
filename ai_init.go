//go:build !noai

package main

import (
	"context"
	"strings"
	"time"

	"github.com/42wim/matterircd/ai"
	"github.com/42wim/matterircd/config"
	"github.com/sirupsen/logrus"
)

const aiEnabled = true

func setAILogger(l *logrus.Entry) {
	ai.SetLogger(l)
}

func setAIUserAgent(ua string) {
	ai.SetUserAgent(ua)
}

func setAIRedactMessageLogs(level config.RedactLogLevel) {
	if level.Enabled() {
		ai.SetRedactModelFunc(func(model string) string {
			return config.RedactLogAIModel(level, model)
		})
		ai.SetRedactMessageLogs(true)

		return
	}

	ai.SetRedactMessageLogs(false)
	ai.SetRedactModelFunc(nil)
}

func aiRedactMessageLogsEnabled() bool {
	return ai.RedactMessageLogsEnabled()
}

func initAI(l *logrus.Entry, aiCfg config.AIConfig, redactLevel config.RedactLogLevel) {
	if l == nil {
		return
	}

	if !aiCfg.Enabled {
		l.Debug("AI summarization is disabled")

		return
	}

	provider := strings.TrimSpace(aiCfg.Provider)
	if provider == "" {
		provider = ai.AIGeminiProvider
	}

	model := aiCfg.GetModel(provider)
	token := aiCfg.GetToken(provider)

	switch strings.ToLower(provider) {
	case ai.AIClaudeProvider, ai.AIAnthropicProvider:
		initClaudeAI(l, aiCfg, provider, model, token, redactLevel)
	case ai.AICopilotProvider, ai.AIGitHubProvider:
		initCopilotAI(l, provider, model, token, redactLevel)
	case ai.AIOpenRouterProvider:
		initOpenRouterAI(l, aiCfg, provider, model, token, redactLevel)
	case ai.AIOpenAIProvider, ai.AIDeepSeekProvider, ai.AIXAIProvider, ai.AIGrokProvider, ai.AIMuseProvider, ai.AIMetaProvider, ai.AIHetznerProvider, ai.AIOllamaProvider, ai.AILocalProvider, ai.AIvLLMProvider:
		initOpenAIAI(l, aiCfg, provider, model, token, redactLevel)
	case ai.AIGeminiProvider, ai.AIGoogleProvider:
		initGeminiAI(l, aiCfg, provider, model, token, redactLevel)
	default:
		l.Warnf("AI summarization enabled, but provider %q is unknown", provider)
	}
}

func initClaudeAI(l *logrus.Entry, aiCfg config.AIConfig, provider, model, token string, redactLevel config.RedactLogLevel) {
	if token == "" {
		l.Warn("AI summarization enabled, but token is missing")

		return
	}

	client, err := ai.NewClaudeClient(token, aiCfg.GetBaseURL(provider), model)
	if err != nil {
		l.Errorf("AI summarization setup error: %v", config.RedactLogError(redactLevel.Enabled(), err))

		return
	}

	l.Infof("AI summarization enabled (default provider: %s, model: %s, url: %s)", provider, config.RedactLogAIModel(redactLevel, model), config.RedactLogURLHost(redactLevel, ai.SanitizeURL(client.BaseURL())))
}

func initCopilotAI(l *logrus.Entry, provider, model, token string, redactLevel config.RedactLogLevel) {
	if token == "" {
		l.Warn("AI summarization enabled, but token is missing")

		return
	}

	_, err := ai.NewCopilotClient(token, model)
	if err != nil {
		l.Errorf("AI summarization setup error: %v", config.RedactLogError(redactLevel.Enabled(), err))

		return
	}

	l.Infof("AI summarization enabled (default provider: %s, model: %s)", provider, config.RedactLogAIModel(redactLevel, model))
}

func initOpenRouterAI(l *logrus.Entry, aiCfg config.AIConfig, provider, model, token string, redactLevel config.RedactLogLevel) {
	if token == "" {
		l.Warn("AI summarization enabled, but token is missing")

		return
	}

	client, err := ai.NewOpenRouterClient(token, aiCfg.GetBaseURL(provider), model)
	if err != nil {
		l.Errorf("AI summarization setup error: %v", config.RedactLogError(redactLevel.Enabled(), err))

		return
	}

	l.Infof("AI summarization enabled (default provider: %s, model: %s, url: %s)", provider, config.RedactLogAIModel(redactLevel, model), config.RedactLogURLHost(redactLevel, ai.SanitizeURL(client.BaseURL())))
}

func initOpenAIAI(l *logrus.Entry, aiCfg config.AIConfig, provider, model, token string, redactLevel config.RedactLogLevel) {
	baseURL := aiCfg.GetBaseURL(provider)
	if baseURL == "" {
		l.Warnf("AI summarization enabled for %s, but url is missing", provider)

		return
	}

	if token == "" && ai.RequiresOpenAIToken(baseURL) {
		l.Warn("AI summarization enabled, but token is missing")

		return
	}

	client, err := ai.NewOpenAIClient(token, baseURL, model)
	if err != nil {
		l.Errorf("AI summarization setup error: %v", config.RedactLogError(redactLevel.Enabled(), err))

		return
	}

	l.Infof("AI summarization enabled (default provider: %s, model: %s, url: %s)", provider, config.RedactLogAIModel(redactLevel, model), config.RedactLogURLHost(redactLevel, ai.SanitizeURL(client.BaseURL())))
}

func initGeminiAI(l *logrus.Entry, aiCfg config.AIConfig, provider, model, token string, redactLevel config.RedactLogLevel) {
	if aiCfg.ServiceAccountFile == "" && token == "" {
		l.Warn("AI summarization enabled, but service_account_file or token is missing")

		return
	}

	if aiCfg.ServiceAccountFile != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		client, err := ai.NewGeminiClient(ctx, aiCfg.ServiceAccountFile, aiCfg.Project, aiCfg.Location, model)
		if err != nil {
			l.Errorf("AI summarization setup error: %v", config.RedactLogError(redactLevel.Enabled(), err))

			return
		}

		l.Infof(
			"AI summarization enabled (default provider: %s, model: %s, project: %s, region: %s)",
			provider, config.RedactLogAIModel(redactLevel, model), config.RedactLogTeam(redactLevel, client.Project()), client.Location(),
		)

		return
	}

	client, err := ai.NewGeminiAPIKeyClient(token, aiCfg.GetBaseURL(provider), model)
	if err != nil {
		l.Errorf("AI summarization setup error: %v", config.RedactLogError(redactLevel.Enabled(), err))

		return
	}

	l.Infof(
		"AI summarization enabled (default provider: %s, model: %s, url: %s)",
		provider, config.RedactLogAIModel(redactLevel, model), config.RedactLogURLHost(redactLevel, ai.SanitizeURL(client.BaseURL())),
	)
}
