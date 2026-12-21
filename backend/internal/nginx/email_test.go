package nginx

import (
	"os/exec"
	"strings"
	"testing"
)

// The email reaches a root shell. Whatever it holds, bash must pass it to
// certbot as one literal argument and never run any of it.
func TestCertbotEmailIsOneLiteralWord(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	for _, email := range []string{
		"ops@example.com",
		"x@$(echo${IFS}INJECTED)",
		"x@`echo INJECTED`",
		`x"@example.com`,
		"o'brien@example.com",
		`x@\$HOME`,
	} {
		c := base()
		c.Email = email
		// Swap certbot for a command that prints its arguments one per line.
		cmd := strings.Replace(certbotCommand(c), "certbot certonly", `printf '%s\n'`, 1)
		out, err := exec.Command("bash", "-c", `WEBROOT=/w; `+cmd).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", email, err, out)
		}
		args := strings.Split(strings.TrimSpace(string(out)), "\n")
		i := slicesIndex(args, "--email")
		if i < 0 || i+1 >= len(args) || args[i+1] != email {
			t.Errorf("email %q reached certbot as %q", email, args)
		}
		if strings.Contains(string(out), "INJECTED") && !strings.Contains(email, "INJECTED") {
			t.Errorf("email %q ran a command", email)
		}
	}
}

func slicesIndex(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}
