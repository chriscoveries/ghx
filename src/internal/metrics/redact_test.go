package metrics

import (
	"reflect"
	"strings"
	"testing"
)

func TestRedactArgs(t *testing.T) {
	const tok = "ghp_abcdefghijklmnopqrstuvwxyz0123"
	tests := []struct {
		name string
		in   []string
		want []string
	}{
		{"plain command untouched",
			[]string{"pr", "view", "42", "--json", "title", "--jq", ".title"},
			[]string{"pr", "view", "42", "--json", "title", "--jq", ".title"}},
		{"header value",
			[]string{"api", "user", "-H", "Authorization: token " + tok},
			[]string{"api", "user", "-H", "Authorization: [REDACTED]"}},
		{"attached headers",
			[]string{"api", "--header=X-Key: abc", "-HAuthorization:x"},
			[]string{"api", "--header=X-Key: [REDACTED]", "-HAuthorization: [REDACTED]"}},
		{"header without colon",
			[]string{"api", "-H", "garbage"},
			[]string{"api", "-H", "[REDACTED]"}},
		{"benign fields kept",
			[]string{"api", "search/issues", "-X", "GET", "-f", "q=repo:o/r is:open", "-F", "per_page=100"},
			[]string{"api", "search/issues", "-X", "GET", "-f", "q=repo:o/r is:open", "-F", "per_page=100"}},
		{"sensitive and file fields",
			[]string{"api", "-f", "client_secret=s3", "--field=api_key=k", "-Fbody=@notes.md"},
			[]string{"api", "-f", "client_secret=[REDACTED]", "--field=api_key=[REDACTED]", "-Fbody=[REDACTED]"}},
		{"bodies",
			[]string{"pr", "create", "-b", "private text", "--body=more", "--body-file", "/tmp/x"},
			[]string{"pr", "create", "-b", "[REDACTED]", "--body=[REDACTED]", "--body-file", "[REDACTED]"}},
		{"stray tokens",
			[]string{"api", "user?access_token=" + tok, "github_pat_11ABCDEFG0123456789_abcdef", "Bearer abc.def"},
			[]string{"api", "user?access_token=[REDACTED]", "[REDACTED]", "Bearer [REDACTED]"}},
		{"trailing value flag", []string{"api", "-H"}, []string{"api", "-H"}},
		{"short flags with equals",
			[]string{"api", "-f=client_secret=s3", "-F=body=@notes.md", "-f=q=repo:o/r", "-H=Authorization: secret", "-H=garbage", "-b=private text"},
			[]string{"api", "-f=client_secret=[REDACTED]", "-F=body=[REDACTED]", "-f=q=repo:o/r", "-H=Authorization: [REDACTED]", "-H=[REDACTED]", "-b=[REDACTED]"}},
		{"short flag equals fields and values",
			[]string{"api", "-f=client_secret=s3", "-F=api_key=k", "-F=body=@notes.md", "-f=q=repo:o/r is:open", "-f=q=Bearer secret123", "-f=", "-b=private text", "-H=Authorization: token " + tok, "-H=garbage"},
			[]string{"api", "-f=client_secret=[REDACTED]", "-F=api_key=[REDACTED]", "-F=body=[REDACTED]", "-f=q=repo:o/r is:open", "-f=q=Bearer [REDACTED]", "-f=", "-b=[REDACTED]", "-H=Authorization: [REDACTED]", "-H=[REDACTED]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RedactArgs(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("RedactArgs(%q)\n got %q\nwant %q", tt.in, got, tt.want)
			}
			for _, a := range got {
				if strings.Contains(a, tok) {
					t.Errorf("token leaked: %q", got)
				}
			}
		})
	}
	if RedactArgs(nil) != nil {
		t.Error("nil args should stay nil")
	}
}

func TestRecordDetailedKeepsArgs(t *testing.T) {
	s := New()
	s.Record("pr_view", "k1", ResultMiss, 1)
	s.RecordDetailed("pr_view", "k2", ResultHit, 1, []string{"pr", "view", "1"}, []string{"pr", "view", "1", "--json", "a"})
	log := s.Log(0)
	if len(log) != 2 || log[0].Args != nil || strings.Join(log[1].Args, " ") != "pr view 1" || len(log[1].Fetch) != 5 {
		t.Fatalf("log = %+v", log)
	}
}

func TestRedactFieldEmptyKey(t *testing.T) {
	for in, want := range map[string]string{
		"=token=x":  "=[REDACTED]",
		"==value":   "=[REDACTED]",
		"=":         "=[REDACTED]",
		"name=okay": "name=okay",
	} {
		if got := redactField(in); got != want {
			t.Errorf("redactField(%q) = %q, want %q", in, got, want)
		}
	}
	got := RedactArgs([]string{"api", "-f", "=token=x"})
	if want := []string{"api", "-f", "=[REDACTED]"}; !reflect.DeepEqual(got, want) {
		t.Errorf("separate value: got %q, want %q", got, want)
	}
	for _, arg := range []string{"-f==token=x", "-F==body=@notes.md", "--raw-field==token=x"} {
		got := RedactArgs([]string{"api", arg})
		if strings.Contains(got[1], "token=x") || strings.Contains(got[1], "notes.md") || !strings.HasSuffix(got[1], "[REDACTED]") {
			t.Errorf("RedactArgs(%q) = %q, value not redacted", arg, got[1])
		}
	}
}
