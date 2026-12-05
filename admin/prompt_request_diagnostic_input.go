package admin

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

const promptRequestDiagnosticInputRoute = "/prompt-filter/requests/:id/diagnostic-input"

var diagnosticPartDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type promptRequestDiagnosticInput struct {
	Text      string `json:"text"`
	Encoding  string `json:"encoding"`
	Truncated bool   `json:"truncated"`
}

// This is an admin archive reader, not the metadata renderer. Never parse,
// normalize, redact, or clip an archived body; invalid UTF-8 is reversible.
func (h *Handler) GetPromptRequestDiagnosticInput(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	q, qerr := url.ParseQuery(c.Request.URL.RawQuery)
	if err != nil || id <= 0 || qerr != nil || len(q["part"]) > 1 || len(q["digest"]) > 1 {
		writeError(c, http.StatusBadRequest, "Invalid archive lookup")
		return
	}
	var body []byte
	switch part := q.Get("part"); part {
	case "", "ingress":
		if len(q["digest"]) != 0 {
			writeError(c, http.StatusBadRequest, "Unexpected input digest")
			return
		}
		r, ok := h.loadPromptRequest(c)
		if !ok {
			return
		}
		body = r.Body
	case "submitted", "error_raw":
		digest := q.Get("digest")
		if !diagnosticPartDigest.MatchString(digest) {
			writeError(c, http.StatusBadRequest, "Invalid archive body digest")
			return
		}
		body, err = h.db.PromptDiagnosticBody(c.Request.Context(), id, part, digest)
		if errors.Is(err, sql.ErrNoRows) {
			writeError(c, http.StatusNotFound, "Archived body not found")
			return
		}
		if err != nil {
			writeInternalError(c, err)
			return
		}
	default:
		writeError(c, http.StatusBadRequest, "Invalid archive body part")
		return
	}
	view := promptRequestDiagnosticInput{Encoding: "utf-8"}
	if utf8.Valid(body) {
		view.Text = string(body)
	} else {
		view.Text = base64.StdEncoding.EncodeToString(body)
		view.Encoding = "base64"
	}
	c.JSON(http.StatusOK, view)
}
