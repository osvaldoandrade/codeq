package cli

import (
	"bufio"
	"fmt"
	"os"
	"strings"

	"golang.org/x/term"
)

func promptSecret(label string) (string, error) {
	fmt.Printf("%s: ", label)
	b, err := termReadPassword()
	fmt.Println()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func termReadPassword() ([]byte, error) {
	fd := int(os.Stdin.Fd())
	if !isTerminal(fd) {
		reader := bufio.NewReader(os.Stdin)
		line, err := reader.ReadString('\n')
		return []byte(strings.TrimSpace(line)), err
	}
	return term.ReadPassword(fd)
}

func isTerminal(fd int) bool {
	return term.IsTerminal(fd)
}

func prompt(r *bufio.Reader, label, def string) string {
	if def != "" {
		fmt.Printf("%s [%s]: ", label, def)
	} else {
		fmt.Printf("%s: ", label)
	}
	line, _ := r.ReadString('\n')
	line = strings.TrimSpace(line)
	if line == "" {
		return def
	}
	return line
}

func promptChoice(r *bufio.Reader, label, def string, allowed []string) string {
	allowedSet := map[string]struct{}{}
	for _, v := range allowed {
		allowedSet[strings.ToLower(v)] = struct{}{}
	}
	for {
		v := strings.ToLower(strings.TrimSpace(prompt(r, label, def)))
		if _, ok := allowedSet[v]; ok {
			return v
		}
		fmt.Printf("Choose one of: %s\n", strings.Join(allowed, ", "))
	}
}

func promptYesNo(r *bufio.Reader, label string, def bool) bool {
	defLabel := "n"
	if def {
		defLabel = "y"
	}
	for {
		v := strings.ToLower(strings.TrimSpace(prompt(r, label+" (y/n)", defLabel)))
		switch v {
		case "y", "yes", "s", "sim", "true", "1":
			return true
		case "n", "no", "nao", "false", "0":
			return false
		}
		fmt.Println("Answer y or n.")
	}
}
