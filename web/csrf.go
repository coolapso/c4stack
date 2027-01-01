package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io/fs"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"
)

// CSRFField is the form field that carries the CSRF token. HTMX and scripts can send
// the token in the CSRFHeader header instead.
const (
	CSRFField  = "csrf_token"
	CSRFHeader = "X-CSRF-Token"
)

// issueCSRFCookie makes sure the browser holds a CSRF cookie. The cookie holds a random
// value; the token forms submit is that value's HMAC, so an attacker who can plant a
// cookie still cannot produce a matching token.
func (s *settings) issueCSRFCookie(c *gin.Context) {
	st := current(c)
	if v, err := c.Cookie(s.csrfCookie); err == nil && validCSRFValue(v) {
		st.csrfValue = v
	} else {
		raw := make([]byte, 32)
		_, _ = rand.Read(raw)
		st.csrfValue = base64.RawURLEncoding.EncodeToString(raw)
		http.SetCookie(c.Writer, &http.Cookie{
			Name:     s.csrfCookie,
			Value:    st.csrfValue,
			Path:     "/",
			HttpOnly: true,
			Secure:   s.secure,
			SameSite: http.SameSiteLaxMode,
		})
	}
	c.Next()
}

// fail stops the request with status, leaving the response unwritten for middleware
// that renders errors.
func fail(c *gin.Context, status int) {
	c.Status(status)
	c.Abort()
}

func validCSRFValue(v string) bool {
	raw, err := base64.RawURLEncoding.DecodeString(v)
	return err == nil && len(raw) == 32
}

func (s *settings) csrfToken(value string) string {
	mac := hmac.New(sha256.New, s.csrfKey)
	mac.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// CSRFToken returns the token that forms on this page must submit.
func CSRFToken(c *gin.Context) string {
	st := current(c)
	return st.settings.csrfToken(st.csrfValue)
}

// CSRF rejects state-changing requests that lack a valid CSRF token or come from
// another origin. Use it on public routes with forms; accounts.RequireSignIn already
// includes it. API-key routes and webhooks must not use it.
//
// Other middleware can call CSRF directly and check c.IsAborted afterwards. A rejected
// request gets only a status, not yet written, so middleware that runs before CSRF can
// render an error page after c.Next.
func CSRF(c *gin.Context) {
	if !unsafeMethod(c.Request.Method) {
		return
	}
	st := current(c)
	if !st.settings.sameOrigin(c.Request.Header.Get("Origin")) {
		fail(c, http.StatusForbidden)
		return
	}
	token := c.GetHeader(CSRFHeader)
	if token == "" {
		if err := parseForm(c.Request); err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				fail(c, http.StatusRequestEntityTooLarge)
			} else if path, ok := errors.AsType[*fs.PathError](err); ok {
				// Not the request's fault: an upload's temporary file can't be written, such
				// as in a container with a read-only file system and no /tmp.
				Log(c).Error("writing an upload to a temporary file", "error", path)
				fail(c, http.StatusInternalServerError)
			} else {
				fail(c, http.StatusBadRequest)
			}
			return
		}
		token = c.Request.PostFormValue(CSRFField)
	}
	want := st.settings.csrfToken(st.csrfValue)
	if !hmac.Equal([]byte(token), []byte(want)) {
		fail(c, http.StatusForbidden)
	}
}

// parseForm parses a urlencoded or multipart body. ParseMultipartForm alone would hide
// a body-limit error behind http.ErrNotMultipart for urlencoded forms.
func parseForm(r *http.Request) error {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
		return r.ParseMultipartForm(32 << 10)
	}
	return r.ParseForm()
}

// sameOrigin reports whether an Origin header names one of the app's origins. Browsers
// send a bare origin; anything with a path is not one.
func (s *settings) sameOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Path != "" {
		return false
	}
	canonical, _, _, err := canonicalOrigin(origin)
	return err == nil && s.origins[canonical]
}
