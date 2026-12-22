package textlimit

import (
	"errors"
	"strings"
	"testing"
)

// LBE-75. Written as escapes, because every character here is one an editor hides.
func TestALineIsOneVisibleLine(t *testing.T) {
	for name, c := range map[string]struct {
		s    string
		want error
	}{
		"plain":                    {"Fix login", nil},
		"at the limit":             {strings.Repeat("\u3042", 20), nil},
		"emoji joined by U+200D":   {"\U0001F469\u200d\U0001F4BB", nil},
		"zero-width inside a word": {"\u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645", nil},
		"empty":                    {"", ErrBlank},
		"spaces":                   {"   ", ErrBlank},
		"ideographic space":        {"\u3000", ErrBlank},
		"only a newline":           {"\n", ErrBlank},
		"zero-width spaces":        {"\u200b\u200b", ErrBlank},
		"word joiner and BOM":      {"\u2060\ufeff", ErrBlank},
		"zero-width space, joiner": {"\u200b\u200d", ErrBlank},
		"Hangul filler":            {"\u3164", ErrBlank},
		"variation selector":       {"\ufe0f", ErrBlank},
		"blank Braille pattern":    {"\u2800", ErrBlank},
		"invisible and spaces":     {" \u200b ", ErrBlank},
		"newline":                  {"two\nlines", ErrControl},
		"carriage return and bell": {"ctl\r\nsecond\u0007", ErrControl},
		"terminal escape":          {"lab\u001b[31m", ErrControl},
		"tab":                      {"a\tb", ErrControl},
		"next line, a C1 control":  {"a\u0085b", ErrControl},
		"line separator":           {"a\u2028b", ErrControl},
		"paragraph separator":      {"a\u2029b", ErrControl},
		"trailing newline":         {"Fix login\n", ErrControl},
		"one character over":       {strings.Repeat("a", 21), ErrTooLong},
	} {
		if err := Line("title", c.s, 20); !errors.Is(err, c.want) {
			t.Errorf("Line, %s: err = %v, want %v", name, err, c.want)
		}

		want := c.want
		if c.s == "" {
			want = nil
		}
		if err := OptionalLine("title", c.s, 20); !errors.Is(err, want) {
			t.Errorf("OptionalLine, %s: err = %v, want %v", name, err, want)
		}
		if err := ChangedLine("title", c.s, "stored", 20); !errors.Is(err, want) {
			t.Errorf("ChangedLine, %s: err = %v, want %v", name, err, want)
		}
		if err := ChangedLine("title", c.s, c.s, 20); err != nil {
			t.Errorf("ChangedLine, %s, unchanged: err = %v, want nil", name, err)
		}
	}
}
