package main

import "testing"

func TestPageLocale(t *testing.T) {
	for in, want := range map[string]string{
		"zh_CN.UTF-8": "zh", "zh-Hans-JP": "zh", "zh_SG": "zh", "zh": "zh",
		"zh_TW.UTF-8": "zh-TW", "zh-Hant-HK": "zh-TW", "zh_HK": "zh-TW",
		"ja_JP.UTF-8": "ja", "ja-JP": "ja", "en_US.UTF-8": "en", "en": "en",
		"ko_KR.UTF-8": "", "de_DE@euro": "",
	} {
		if got := pageLocale(in); got != want {
			t.Errorf("pageLocale(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRecapLocaleFromEnvironment(t *testing.T) {
	t.Setenv("LC_ALL", "")
	t.Setenv("LC_MESSAGES", "")
	t.Setenv("LANGUAGE", "")
	t.Setenv("LANG", "ja_JP.UTF-8")
	if osLanguage() != "" {
		t.Skip("this system names its own language")
	}
	if got, _ := recapLocale(""); got != "ja" {
		t.Fatalf("LANG=ja_JP gave %q", got)
	}
	t.Setenv("LANG", "ko_KR.UTF-8")
	if got, _ := recapLocale(""); got != "en" {
		t.Fatalf("LANG=ko_KR gave %q, want English", got)
	}
	t.Setenv("LC_ALL", "zh_TW.UTF-8")
	if got, _ := recapLocale(""); got != "zh-TW" {
		t.Fatalf("LC_ALL=zh_TW gave %q", got)
	}
	if got, _ := recapLocale("ja"); got != "ja" {
		t.Fatalf("--lang ja gave %q", got)
	}
	if _, err := recapLocale("fr"); err == nil {
		t.Fatal("--lang fr was accepted")
	}
}
