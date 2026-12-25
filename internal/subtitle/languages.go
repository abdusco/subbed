package subtitle

import (
	"fmt"
	"regexp"
	"strings"
)

// LanguageCodePattern matches the codes used for subtitles: "en", "tr", "pt-br", "eng".
var LanguageCodePattern = regexp.MustCompile(`^[a-z]{2,3}(-[a-z0-9]{2,8})?$`)

// LanguageOption is a language offered in UI pickers.
type LanguageOption struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

// CommonLanguages is the curated list of languages offered in UI pickers, in display order.
var CommonLanguages = []LanguageOption{
	{Code: "ar", Name: "العربية"},
	{Code: "de", Name: "Deutsch"},
	{Code: "en", Name: "English"},
	{Code: "es", Name: "Español"},
	{Code: "fr", Name: "Français"},
	{Code: "hi", Name: "हिन्दी"},
	{Code: "it", Name: "Italiano"},
	{Code: "ja", Name: "日本語"},
	{Code: "ko", Name: "한국어"},
	{Code: "nl", Name: "Nederlands"},
	{Code: "pl", Name: "Polski"},
	{Code: "pt-br", Name: "Português (Brasil)"},
	{Code: "ru", Name: "Русский"},
	{Code: "tr", Name: "Türkçe"},
	{Code: "uk", Name: "Українська"},
	{Code: "zh", Name: "中文"},
}

var languageNames = map[string]string{
	"ar": "Arabic", "bg": "Bulgarian", "cs": "Czech", "da": "Danish", "de": "German", "el": "Greek", "en": "English",
	"es": "Spanish", "fa": "Persian", "fi": "Finnish", "fr": "French", "he": "Hebrew", "hi": "Hindi", "hr": "Croatian",
	"hu": "Hungarian", "id": "Indonesian", "it": "Italian", "ja": "Japanese", "ko": "Korean", "nl": "Dutch",
	"no": "Norwegian", "pl": "Polish", "pt": "Portuguese", "pt-br": "Brazilian Portuguese", "ro": "Romanian",
	"ru": "Russian", "sk": "Slovak", "sr": "Serbian", "sv": "Swedish", "th": "Thai", "tr": "Turkish",
	"uk": "Ukrainian", "vi": "Vietnamese", "zh": "Chinese", "zh-cn": "Simplified Chinese", "zh-tw": "Traditional Chinese",
}

var iso639_2 = map[string]string{
	"ar": "ara", "bg": "bul", "cs": "ces", "da": "dan", "de": "deu", "el": "ell", "en": "eng",
	"es": "spa", "fa": "fas", "fi": "fin", "fr": "fra", "he": "heb", "hi": "hin", "hr": "hrv",
	"hu": "hun", "id": "ind", "it": "ita", "ja": "jpn", "ko": "kor", "nl": "nld",
	"no": "nor", "pl": "pol", "pt": "por", "ro": "ron", "ru": "rus", "sk": "slk",
	"sr": "srp", "sv": "swe", "th": "tha", "tr": "tur", "uk": "ukr", "vi": "vie", "zh": "zho",
}

// LanguageName returns the English name for a language code, used in translation prompts.
func LanguageName(code string) string {
	if name, found := languageNames[strings.ToLower(strings.TrimSpace(code))]; found {
		return name
	}
	return fmt.Sprintf("the language with the code %q", code)
}

// ISO639_2 returns the 3-letter ISO-639-2 code for MP4 subtitle metadata, or "und" if unknown.
func ISO639_2(code string) string {
	base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(code)), "-")
	if len(base) == 3 {
		return base
	}
	if three, found := iso639_2[base]; found {
		return three
	}
	return "und"
}
