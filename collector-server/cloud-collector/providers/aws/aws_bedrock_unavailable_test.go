package aws

import (
	"errors"
	"testing"

	"github.com/aws/smithy-go"
)

func TestIsBedrockApiUnavailable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain string error", errors.New("boom"), false},
		{"UnknownOperationException", &smithy.GenericAPIError{Code: "UnknownOperationException"}, true},
		{"AuthFailure", &smithy.GenericAPIError{Code: "AuthFailure"}, true},
		{"UnrecognizedClientException", &smithy.GenericAPIError{Code: "UnrecognizedClientException"}, true},
		{"region message", &smithy.GenericAPIError{Code: "ValidationException", Message: "Bedrock is not supported in this region"}, true},
		// us-west-1 ListCustomModels: HTTP 400 ValidationException "Unknown operation".
		{"validation unknown operation", &smithy.GenericAPIError{Code: "ValidationException", Message: "Unknown operation"}, true},
		{"validation unknown operation mixed case", &smithy.GenericAPIError{Code: "ValidationException", Message: " unknown Operation "}, true},
		{"other validation error still surfaces", &smithy.GenericAPIError{Code: "ValidationException", Message: "1 validation error detected: Value at 'maxResults' failed to satisfy constraint"}, false},
		{"unknown operation under another code still surfaces", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "Unknown operation"}, false},
		{"access denied still surfaces", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "no perms"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isBedrockApiUnavailable(c.err); got != c.want {
				t.Fatalf("isBedrockApiUnavailable=%v, want %v", got, c.want)
			}
		})
	}
}
