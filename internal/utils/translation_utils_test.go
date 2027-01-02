package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestNormalizeLang(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "simple lowercase",
			input: "fr",
			want:  "fr",
		},
		{
			name:  "simple uppercase",
			input: "EN",
			want:  "en",
		},
		{
			name:  "region casing normalized to lowercase",
			input: "fr-CA",
			want:  "fr-ca",
		},
		{
			name:  "mixed case regional tag",
			input: "pT-bR",
			want:  "pt-br",
		},
		{
			name:  "underscore replaced with hyphen",
			input: "fr_CA",
			want:  "fr-ca",
		},
		{
			name:  "leading and trailing whitespace trimmed",
			input: "  en_US  ",
			want:  "en-us",
		},
		{
			name:  "script subtag preserved and lowercased",
			input: "zh_Hant",
			want:  "zh-hant",
		},
		{
			name:  "empty string stays empty",
			input: "",
			want:  "",
		},
		{
			name:  "whitespace only becomes empty",
			input: "   ",
			want:  "",
		},
		{
			name:  "invalid tag falls back to lowercased trimmed string",
			input: "not_a_valid_lang_12345",
			want:  "not-a-valid-lang-12345",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, NormalizeLang(tc.input))
		})
	}
}
