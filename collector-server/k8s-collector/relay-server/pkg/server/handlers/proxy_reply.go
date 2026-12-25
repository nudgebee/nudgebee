package handlers

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"unsafe"

	"github.com/gin-gonic/gin"

	"nudgebee/relay-server/pkg/models"
	"nudgebee/relay-server/pkg/utils"
)

// errProxyBodyWrite is a failure to write an already-started response body:
// the status and headers are on the wire, so the caller can only log it.
var errProxyBodyWrite = errors.New("writing proxied body")

// writeProxiedReply unwraps an agent's AgentResponse → HTTPResponse reply and
// writes it to c as the upstream's own status, headers and body, except that a
// redirect is refused (utils.RefuseAgentRedirect).
//
// It holds as few copies of the reply as it can, because each one is the size
// of the whole reply and a burst of large replies is what runs the relay out of
// memory. respBytes is not used again once AgentResponse is parsed, ar.Data is
// cleared once HTTPResponse is, and the base64 body is decoded straight into the response
// rather than into a buffer, so at most two copies are live at a time (the
// previous decode-then-write held four). maxProxyUnwrapFactor pins that.
//
// A reply the relay made itself (an error) is answered by writeRelayErrorReply
// and returned with its Data intact so the caller can log it. Malformed replies are
// answered with a 500 before any of the body is written; a body that turns out
// not to be valid base64 part-way through can only be cut short, since its
// status and headers are already sent.
func writeProxiedReply(c *gin.Context, respBytes []byte) (ar models.AgentResponse, err error) {
	if err := json.Unmarshal(respBytes, &ar); err != nil {
		c.JSON(http.StatusInternalServerError, utils.BuildError(500, "invalid agent response"))
		return ar, err
	}
	if writeRelayErrorReply(c, ar) {
		return ar, nil
	}
	var hrResp models.HTTPResponse
	// Parse ar.Data in place: []byte(ar.Data) would be one more copy of the
	// whole reply, and json.Unmarshal only reads its input.
	err = json.Unmarshal(unsafe.Slice(unsafe.StringData(ar.Data), len(ar.Data)), &hrResp)
	ar.Data = ""
	if err != nil {
		c.JSON(http.StatusInternalServerError, utils.BuildError(500, "invalid HTTP response"))
		return ar, err
	}

	if utils.RefuseAgentRedirect(c, hrResp.StatusCode) {
		return ar, nil
	}

	// Headers before the status: a writer that commits on WriteHeader would
	// drop any set after it.
	utils.CopyAgentHeaders(c, hrResp.Header)
	c.Status(hrResp.StatusCode)
	if _, err := io.Copy(c.Writer, base64.NewDecoder(base64.StdEncoding, strings.NewReader(hrResp.Body))); err != nil {
		return ar, errors.Join(errProxyBodyWrite, err)
	}
	// An empty body still has to send the status line.
	c.Writer.WriteHeaderNow()
	return ar, nil
}
