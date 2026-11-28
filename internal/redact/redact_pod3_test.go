package redact

import (
	"strings"
	"testing"
)

func TestConversationalRUAndENCredentialPairsRedacted(t *testing.T) {
	cases := []struct {
		in   string
		gone string
		keep []string
	}{
		{
			in:   "логин admin пароль mysecretpass",
			gone: "mysecretpass",
			keep: []string{"логин admin", "пароль"},
		},
		{
			in:   "логин: user123, пароль — qwerty12345",
			gone: "qwerty12345",
			keep: []string{"логин: user123", "пароль —"},
		},
		{
			in:   "пароль от аккаунта superpass99",
			gone: "superpass99",
			keep: []string{"пароль от аккаунта"},
		},
		{
			in:   "пароль такой: SecretWord",
			gone: "SecretWord",
			keep: []string{"пароль такой:"},
		},
		{
			in:   "username admin password mysecretpass",
			gone: "mysecretpass",
			keep: []string{"username admin", "password"},
		},
		{
			in:   "login: root pass: hunter2secret",
			gone: "hunter2secret",
			keep: []string{"login: root", "pass:"},
		},
		{
			in:   "user: demo / password: ChangeMeNow",
			gone: "ChangeMeNow",
			keep: []string{"user: demo", "password:"},
		},
	}
	for _, tc := range cases {
		got, counts := Text(tc.in)
		if strings.Contains(got, tc.gone) {
			t.Errorf("secret %q leaked in %q -> %q", tc.gone, tc.in, got)
		}
		if counts.Total() == 0 {
			t.Errorf("expected redaction count > 0 for %q, got %#v", tc.in, counts)
		}
		for _, k := range tc.keep {
			if !strings.Contains(got, k) {
				t.Errorf("context %q dropped from %q -> %q", k, tc.in, got)
			}
		}
	}
}

func TestConversationalCredentialsLeaveProseUntouched(t *testing.T) {
	prose := []string{
		"password: hunter2",
		"password authentication failed for user deploy",
		"for user deploy, password authentication failed",
		"the user needs password reset",
		"пароль: неправильный",
		"пароль от вина был простой",
		"пароль от сервиса неправильный",
		"пароль от стейджа лежит в vault, ключ: см. README",
		"пароль не подошёл, пробую снова",
		"пароль это неправильный",
		"password: аутентификация",
		"password: переменная",
	}
	for _, in := range prose {
		got, counts := Text(in)
		if got != in || counts.Total() != 0 {
			t.Errorf("false positive on %q: got=%q counts=%#v", in, got, counts)
		}
	}
}
