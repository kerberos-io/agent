package http

import (
	stdhttp "net/http"
	"net/http/httptest"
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
