package testkit

import (
	"bytes"
	"html/template"
	"testing"

	"github.com/stretchr/testify/require"
)

// The callback page's deep link reaches the helper only through html/template's
// JavaScript escaping, so the extraction is checked against a page rendered the
// same way the AppView renders it: the <meta refresh> URL becomes #ZgotmplZ for
// the social.coves: scheme and & becomes & in the script.
func TestExtractMobileDeepLink_ReadsTheScriptLiteral(t *testing.T) {
	page := template.Must(template.New("page").Parse(
		`<meta http-equiv="refresh" content="1;url={{.}}"><script>
    window.location.href = {{.}};
  </script>`))
	var rendered bytes.Buffer
	require.NoError(t, page.Execute(&rendered, "social.coves:/callback?code=Ab-_9&state=s.t~u-1"))

	link, err := extractMobileDeepLink(rendered.Bytes())
	require.NoError(t, err)
	require.Equal(t, "social.coves", link.Scheme)
	require.Equal(t, "/callback", link.Path)
	require.Equal(t, "Ab-_9", link.Query().Get("code"))
	require.Equal(t, "s.t~u-1", link.Query().Get("state"))
}

func TestExtractMobileDeepLink_FailsWithoutTheScript(t *testing.T) {
	_, err := extractMobileDeepLink([]byte(`<meta http-equiv="refresh" content="1;url=#ZgotmplZ">`))
	require.Error(t, err)
}
