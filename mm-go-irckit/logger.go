package irckit

import (
	"sync"

	"github.com/sirupsen/logrus"
)

var (
	logger     = logrus.NewEntry(logrus.New())
	logLevelMu sync.RWMutex
	LogLevel   string
)

func SetLogger(l *logrus.Entry) {
	if l == nil {
		return
	}

	logger = l
}

func SetLogLevel(level string) {
	logLevelMu.Lock()
	LogLevel = level
	logLevelMu.Unlock()
}

func IsDebugLevel() bool {
	logLevelMu.RLock()
	defer logLevelMu.RUnlock()

	return LogLevel == "debug"
}
