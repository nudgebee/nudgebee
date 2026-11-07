package aws

import (
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDNSFailureIsRegionUnreachable(t *testing.T) {
	err := fmt.Errorf("operation error: %w", &net.DNSError{Err: "no such host", Name: "ecs.me-south-1.amazonaws.com"})
	assert.True(t, isRegionUnreachable(err))
	assert.Equal(t, regionSkipUnreachable, classifyRegionSkip(err))
}
