package http

import (
	stdhttp "net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestSwaggerFollowsTheEnvironment(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := map[string]int{
		"":      stdhttp.StatusOK,
		"true":  stdhttp.StatusOK,
		"false": stdhttp.StatusNotFound,
		"FALSE": stdhttp.StatusNotFound,
		"0":     stdhttp.StatusNotFound,
		"off":   stdhttp.StatusNotFound,
	}
	for value, want := range cases {
		t.Setenv("AGENT_ENABLE_SWAGGER", value)
		router := gin.New()
		registerSwagger(router)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest("GET", "/swagger/index.html", nil))
		if response.Code != want {
			t.Errorf("AGENT_ENABLE_SWAGGER=%q: got %d, want %d", value, response.Code, want)
		}
	}
}

func TestSwaggerServesItsFiles(t *testing.T) {
	t.Setenv("AGENT_ENABLE_SWAGGER", "true")
	gin.SetMode(gin.TestMode)
	router := gin.New()
	registerSwagger(router)
	for path, want := range map[string]struct {
		code        int
		contentType string
	}{
		"index.html":           {stdhttp.StatusOK, "text/html"},
		"doc.json":             {stdhttp.StatusOK, "application/json"},
		"swagger-ui-bundle.js": {stdhttp.StatusOK, "application/javascript"},
		"swagger-ui.css":       {stdhttp.StatusOK, "text/css"},
		"favicon-32x32.png":    {stdhttp.StatusOK, "image/png"},
		"unknown.js":           {stdhttp.StatusNotFound, ""},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest("GET", "/swagger/"+path, nil))
		if response.Code != want.code || !strings.HasPrefix(response.Header().Get("Content-Type"), want.contentType) {
			t.Errorf("%s: got %d %q, want %d %q", path, response.Code, response.Header().Get("Content-Type"), want.code, want.contentType)
		}
	}
}
