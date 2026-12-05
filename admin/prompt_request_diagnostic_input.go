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

	"github.com/codex2api/database"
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
	lookupID := c.Param("id")
	id, idErr := strconv.ParseInt(lookupID, 10, 64)
	numeric := idErr == nil && id > 0
	q, qerr := url.ParseQuery(c.Request.URL.RawQuery)
	if (!numeric && !database.IsFailureDiagnosticCaptureID(lookupID)) || qerr != nil || len(q["part"]) > 1 || len(q["digest"]) > 1 {
		writeError(c, http.StatusBadRequest, "Invalid archive lookup")
		return
	}
	part, digest := q.Get("part"), q.Get("digest")
	switch part {
	case "", "ingress":
		if len(q["digest"]) != 0 {
			writeError(c, http.StatusBadRequest, "Unexpected input digest")
			return
		}
		part = "ingress"
	case "submitted", "error_raw":
		if !diagnosticPartDigest.MatchString(digest) {
			writeError(c, http.StatusBadRequest, "Invalid archive body digest")
			return
		}
	default:
		writeError(c, http.StatusBadRequest, "Invalid archive body part")
		return
	}
	ctx := c.Request.Context()
	var body []byte
	var err error
	notFound := "Archived body not found"
	switch {
	case !numeric:
		body, err = h.db.FailureDiagnosticBody(ctx, lookupID, part, digest)
	case part == "ingress":
		var r database.PromptRequestBody
		r, err = h.db.GetPromptRequest(ctx, id)
		body = r.Body
		notFound = "Request record not found"
	default:
		body, err = h.db.PromptDiagnosticBody(ctx, id, part, digest)
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeError(c, http.StatusNotFound, notFound)
		return
	}
	if err != nil {
		writeError(c, http.StatusInternalServerError, "Could not read archived body")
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
