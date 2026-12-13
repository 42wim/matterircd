package irckit

import (
	"github.com/sirupsen/logrus"
)

var (
	logger   = logrus.NewEntry(logrus.New())
	LogLevel string
)

func SetLogger(l *logrus.Entry) {
	if l == nil {
		return
	}

	logger = l
}

func SetLogLevel(level string) {
	LogLevel = level
}

func IsDebugLevel() bool {
	return LogLevel == "debug"
}
