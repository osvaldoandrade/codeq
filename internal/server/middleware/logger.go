package middleware

import (
	"log/slog"

	"github.com/gin-gonic/gin"
)

const loggerContextKey = "logger"

func LoggerMiddleware(logger *slog.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Set(loggerContextKey, logger)
		c.Next()
	}
}

// requestLogger returns the logger LoggerMiddleware put in the context, or nil
// when the handler runs without it.
func requestLogger(c *gin.Context) *slog.Logger {
	v, _ := c.Get(loggerContextKey)
	logger, _ := v.(*slog.Logger)
	return logger
}
