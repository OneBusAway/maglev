package utils

import (
	"strings"

	"golang.org/x/text/language"
)

// NormalizeLang normalizes language variants like
// fr-CA, fr-ca, fr_ca for example so they can all match
// when fetching from the cache
func NormalizeLang(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "_", "-"))
	if tag, err := language.Parse(s); err == nil && tag != language.Und {
		return strings.ToLower(tag.String())
	}
	return strings.ToLower(s)
}

// SliceToPtrs converts a []T into a []*T pointing to each element.
func SliceToPtrs[T any](items []T) []*T {
	if items == nil {
		return nil
	}
	ptrs := make([]*T, len(items))
	for i := range items {
		ptrs[i] = &items[i]
	}
	return ptrs
}
