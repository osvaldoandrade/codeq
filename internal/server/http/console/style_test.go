package console

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var customColor = regexp.MustCompile(`--([a-z-]+): #([0-9a-f]{6});`)

// colors reads the custom colors out of a part of the style sheet.
func colors(style string) map[string]string {
	found := map[string]string{}
	for _, match := range customColor.FindAllStringSubmatch(style, -1) {
		found[match[1]] = match[2]
	}
	return found
}

// luminance is the relative luminance of WCAG 2.
func luminance(color string) float64 {
	value, _ := strconv.ParseUint(color, 16, 32)
	light := func(shift uint) float64 {
		c := float64(value>>shift&0xff) / 255
		if c <= 0.04045 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	return 0.2126*light(16) + 0.7152*light(8) + 0.0722*light(0)
}

func contrast(a, b string) float64 {
	x, y := luminance(a), luminance(b)
	return (max(x, y) + 0.05) / (min(x, y) + 0.05)
}

// Every text can be read on every ground it is on, in both themes: 4.5 to 1 for a
// text and 3 to 1 for the edge of a control, as WCAG 2 (AA) has it.
func TestColorsCanBeReadInBothThemes(t *testing.T) {
	t.Parallel()
	light, dark, found := strings.Cut(embeddedFiles(t)["static/console.css"], "@media (prefers-color-scheme: dark)")
	if !found {
		t.Fatal("the style sheet has no dark theme")
	}
	dark, _, _ = strings.Cut(dark, "/* ---")
	light, _, _ = strings.Cut(light, "@media")
	if got, want := len(colors(dark)), len(colors(light)); got != want || got < 8 {
		t.Fatalf("the dark theme has %d colors and the light one %d", got, want)
	}
	for theme, c := range map[string]map[string]string{"light": colors(light), "dark": colors(dark)} {
		for _, pair := range []struct {
			front, back string
			least       float64
		}{
			{"text", "ground", 7},
			{"text", "raised", 7},
			{"muted", "ground", 4.5},
			{"muted", "raised", 4.5},
			{"accent", "ground", 4.5},
			{"accent", "raised", 4.5},
			{"good", "ground", 4.5},
			{"good", "raised", 4.5},
			{"warn", "ground", 4.5},
			{"warn", "raised", 4.5},
			{"bad", "ground", 4.5},
			{"bad", "raised", 4.5},
			{"on-color", "accent", 4.5},
			{"on-color", "bad", 4.5},
			{"edge", "ground", 3},
		} {
			front, back := c[pair.front], c[pair.back]
			if front == "" || back == "" {
				t.Fatalf("the %s theme lacks %s or %s", theme, pair.front, pair.back)
			}
			if got := contrast(front, back); got < pair.least {
				t.Errorf("%s theme: %s on %s has a contrast of %.2f to 1, want %.1f", theme, pair.front, pair.back, got, pair.least)
			}
		}
	}
}
