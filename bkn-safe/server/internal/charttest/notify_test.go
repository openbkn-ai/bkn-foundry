package charttest

import "testing"

// The notify URL must reach the container even when no other env is rendered,
// and leaving it empty must add nothing.
func TestNotifyURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"off by default", nil, ""},
		{"only env", []string{"--set", "bundledDeps.ssoTokenHook.enabled=false", "--set", "bknNotify.url=http://bkn-notify:8080"}, "http://bkn-notify:8080"},
		{"with sso env", []string{"--set", "bknNotify.url=http://bkn-notify:8080"}, "http://bkn-notify:8080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			objects, err := render(t, tc.args...)
			if err != nil {
				t.Fatal(err)
			}
			env, ok := envs(find(t, objects, "Deployment", "bkn-safe"))["BKN_NOTIFY_URL"]
			if tc.want == "" && ok {
				t.Fatalf("BKN_NOTIFY_URL rendered as %q, want none", env.Value)
			}
			if tc.want != "" && env.Value != tc.want {
				t.Fatalf("BKN_NOTIFY_URL = %q, want %q", env.Value, tc.want)
			}
		})
	}
}
