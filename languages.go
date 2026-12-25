package main

import "subbed/internal/subtitle"

var languageCodePattern = subtitle.LanguageCodePattern

func languageName(code string) string {
	return subtitle.LanguageName(code)
}
