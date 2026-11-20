package middleware

import (
	"github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
)

// AbortWithRequestBodyReadFailure writes the shared response for a failed body
// read in middleware that inspects the body before the handler. It applies the
// same classification, client message, protocol-shaped error body and
// payload-free diagnostics as the gateway handlers, so a body read in
// middleware fails exactly as it would in the handler.
func AbortWithRequestBodyReadFailure(c *gin.Context, component string, err error) {
	failure := httputil.DescribeRequestBodyReadFailure(c.Request, err)
	if failure.Kind != httputil.RequestBodyReadErrorMaxBytes {
		logRequestBodyReadFailure(c, component, failure)
	}
	if service.XSciAnthropicSurface(c) { // [OXSCI] P160 T9
		service.XSciWriteGatewayError(c, service.XSciClassifyGatewayError(failure.Status, "invalid_request_error", "", failure.ClientMessage()), false)
		c.Abort()
		return
	}
	writeGatewayInvalidRequest(c, failure.Status, failure.ClientMessage())
	c.Abort()
}

func logRequestBodyReadFailure(c *gin.Context, component string, failure httputil.RequestBodyReadFailure) {
	fields := append([]zap.Field{zap.String("component", component)}, failure.LogFields()...)
	logger.FromContext(c.Request.Context()).Warn("read request body failed", fields...)
}
