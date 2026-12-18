// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package i18n

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
)

func TestRequestPreferenceAndSafeCookie(t *testing.T) {
	for _, tc := range []struct{ query, cookie, browser, want string }{
		{"lang=es-MX&ui_locales=pt", "pt", "en", "es"},
		{"ui_locales=sv+pt-BR+es", "es", "en", "pt"},
		{"lang=unsupported", "pt-PT", "es", "pt"},
		{"", "", "en;q=0.2,es-AR;q=0.9,pt;q=0.5", "es"},
		{"", "", "pt;q=0,es;q=invalid,sv", "en"},
		{"lang=de-AT", "", "en", "de"},
		{"ui_locales=fr-CA+en", "", "en", "fr"},
		{"", "it-CH", "en", "it"},
		{"", "", "en;q=0.5,hi-IN;q=0.9", "hi"},
		{"", "", "bn-BD,en;q=0.8", "bn"},
		{"", "", "uk-UA;q=0.9,en;q=0.5", "uk"},
		{"lang=zh-CN", "", "en", "zh"},
		{"ui_locales=ja-JP+en", "", "en", "ja"},
		{"", "", "en;q=0.5,ko-KR;q=0.9", "ko"},
		{"lang=ru-RU", "", "en", "ru"},
		{"ui_locales=ar-SA+en", "", "en", "ar"},
		{"", "he-IL", "en", "he"},
		{"", "", "en;q=0.5,iw-IL;q=0.9", "he"},
		{"lang=pl-PL", "", "en", "pl"},
		{"ui_locales=nl-BE+en", "", "en", "nl"},
		{"", "", "en;q=0.5,tr-TR;q=0.9", "tr"},
	} {
		r := httptest.NewRequest(http.MethodGet, "https://lens.example/?"+tc.query, nil)
		r.Header.Set("Accept-Language", tc.browser)
		if tc.cookie != "" {
			r.AddCookie(&http.Cookie{Name: "elcano_language", Value: tc.cookie})
		}
		if got := RequestLanguage(r); got != tc.want {
			t.Errorf("%+v: %q", tc, got)
		}
	}
	recorder := httptest.NewRecorder()
	Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if Language(w) != "pt" {
			t.Fatal(Language(w))
		}
	})).ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "https://lens.example/?lang=pt-BR", nil))
	cookies := recorder.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal(cookies)
	}
	c := cookies[0]
	if c.Name != "elcano_language" || c.Value != "pt" || c.Domain != "" || c.Path != "/" || !c.Secure || !c.HttpOnly || c.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie %+v", c)
	}
}

func TestDisplayLanguageLeavesAuthenticationRequestUnchanged(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "https://lens.example/auth/callback?state=opaque%2bstate&code=one-time", nil)
	r.Header.Set("Accept-Language", "en")
	w := httptest.NewRecorder()
	displayWriter, displayRequest := WithDisplayLanguage(w, r, "pt-BR")
	if Language(displayWriter) != "pt" || RequestLanguage(displayRequest) != "pt" {
		t.Fatal("presentation layers disagree")
	}
	if RequestLanguage(r) != "en" || Language(w) != "en" || r.URL.RawQuery != "state=opaque%2bstate&code=one-time" || displayRequest.URL != r.URL {
		t.Fatal("display override changed authentication request or original writer")
	}
	if ignoredWriter, ignoredRequest := WithDisplayLanguage(w, r, "//evil.example"); ignoredWriter != w || ignoredRequest != r {
		t.Fatal("unsupported display language accepted")
	}
}

func TestLanguageURLPreservesOpaqueQueryFields(t *testing.T) {
	for _, language := range []string{"es", "pt", "de", "fr", "it", "hi", "bn", "uk", "zh", "ja", "ko", "ru", "ar", "he", "pl", "nl", "tr"} {
		source := "/jobs/a%2Fb?q=alpha;beta&opaque=100%done&%zz=opaque&filter=a%26b&filter=c&empty=&flag&&l%61ng=en&%6cang=pt#saved"
		want := "/jobs/a%2Fb?q=alpha;beta&opaque=100%done&%zz=opaque&filter=a%26b&filter=c&empty=&flag&&lang=" + language + "#saved"
		if got := URL(source, language+"-XX", "lang"); got != want {
			t.Fatalf("unrelated URL data changed: %q, want %q", got, want)
		}
		if got := URL(source, "unsupported", "lang"); got != source {
			t.Fatal("unsupported locale changed URL")
		}
	}
	if got := URL("https://auth.example/authorize?state=A%2bB%2fC%3d&ui%5flocales=en", "pt", "ui_locales"); got != "https://auth.example/authorize?state=A%2bB%2fC%3d&ui_locales=pt" {
		t.Fatal("OAuth state encoding changed", got)
	}
}

func TestCatalogsKeepMessageSlotsAndOpaqueValues(t *testing.T) {
	slots := regexp.MustCompile(`\{[0-9]+\}|%(?:\.[0-9]+)?[sdqvf]`)
	for language, catalog := range languageCatalogs {
		if language == "en" {
			continue
		}
		if len(catalog) < 250 {
			t.Fatalf("%s catalog incomplete: %d", language, len(catalog))
		}
		for source, target := range catalog {
			if strings.TrimSpace(target) == "" {
				t.Errorf("%s empty %q", language, source)
			}
			a, b := slots.FindAllString(source, -1), slots.FindAllString(target, -1)
			sort.Strings(a)
			sort.Strings(b)
			if !reflect.DeepEqual(a, b) {
				t.Errorf("%s slots %q -> %q", language, source, target)
			}
			for _, other := range supportedLanguages {
				if other == "en" {
					continue
				}
				if _, ok := languageCatalogs[other][source]; !ok {
					t.Errorf("%s missing %q", other, source)
				}
			}
		}
	}
	if got := T("es", "Deleted {0}", "{1}<customer>.csv"); got != "Se ha eliminado {1}<customer>.csv" {
		t.Fatal(got)
	}
	if got := Message("pt", "Invalid model id: customer/model"); got != "ID de modelo inválido: customer/model" {
		t.Fatal(got)
	}
	if got := Message("de", "Invalid model id: customer/model"); got != "Ungültige Modell-ID: customer/model" {
		t.Fatal(got)
	}
	if got := Message("fr", "Invalid model id: customer/model"); got != "ID de modèle non valide : customer/model" {
		t.Fatal(got)
	}
	if got := Message("it", "Invalid model id: customer/model"); got != "ID modello non valido: customer/model" {
		t.Fatal(got)
	}
	if got := Message("hi", "Invalid model id: customer/model"); got != "अमान्य मॉडल आईडी: customer/model" {
		t.Fatal(got)
	}
	if got := Message("bn", "Invalid model id: customer/model"); got != "অবৈধ মডেল আইডি: customer/model" {
		t.Fatal(got)
	}
	if got := Message("uk", "Invalid model id: customer/model"); got != "Некоректний ID моделі: customer/model" {
		t.Fatal(got)
	}
	if got := Message("zh", "Invalid model id: customer/model"); got != "模型 ID 无效：customer/model" {
		t.Fatal(got)
	}
	if got := Message("ja", "Invalid model id: customer/model"); got != "無効なモデル ID: customer/model" {
		t.Fatal(got)
	}
	if got := Message("ko", "Invalid model id: customer/model"); got != "유효하지 않은 모델 ID: customer/model" {
		t.Fatal(got)
	}
	if got := Message("ru", "Invalid model id: customer/model"); got != "Некорректный ID модели: customer/model" {
		t.Fatal(got)
	}
	if got := Message("ar", "Invalid model id: customer/model"); got != "معرّف النموذج غير صالح: customer/model" {
		t.Fatal(got)
	}
	if got := Message("he", "Invalid model id: customer/model"); got != "מזהה מודל לא תקין: customer/model" {
		t.Fatal(got)
	}
	if got := Message("pl", "Invalid model id: customer/model"); got != "Nieprawidłowy identyfikator modelu: customer/model" {
		t.Fatal(got)
	}
	if got := Message("nl", "Invalid model id: customer/model"); got != "Ongeldige model-ID: customer/model" {
		t.Fatal(got)
	}
	if got := Message("tr", "Invalid model id: customer/model"); got != "Geçersiz model kimliği: customer/model" {
		t.Fatal(got)
	}
	if got := Message("es", "customer text should stay unchanged"); got != "customer text should stay unchanged" {
		t.Fatal(got)
	}
	for _, tc := range []struct{ lang, want4, want5, want6 string }{
		{"en", "1,234", "12,345", "123,456"},
		{"es", "1234", "12.345", "123.456"},
		{"pt", "1.234", "12.345", "123.456"},
		{"de", "1.234", "12.345", "123.456"},
		{"fr", "1\u202f234", "12\u202f345", "123\u202f456"},
		{"it", "1234", "12.345", "123.456"},
		{"hi", "1,234", "12,345", "1,23,456"},
		{"bn", "1,234", "12,345", "1,23,456"},
		{"uk", "1\u00a0234", "12\u00a0345", "123\u00a0456"},
		{"zh", "1,234", "12,345", "123,456"},
		{"ja", "1,234", "12,345", "123,456"},
		{"ko", "1,234", "12,345", "123,456"},
		{"ru", "1\u00a0234", "12\u00a0345", "123\u00a0456"},
		{"ar", "1,234", "12,345", "123,456"},
		{"he", "1,234", "12,345", "123,456"},
		{"pl", "1234", "12\u00a0345", "123\u00a0456"},
		{"nl", "1.234", "12.345", "123.456"},
		{"tr", "1.234", "12.345", "123.456"},
	} {
		if got := Number(1234, tc.lang); got != tc.want4 {
			t.Errorf("%s 4-digit: %q, want %q", tc.lang, got, tc.want4)
		}
		if got := Number(12345, tc.lang); got != tc.want5 {
			t.Errorf("%s 5-digit: %q, want %q", tc.lang, got, tc.want5)
		}
		if got := Number(123456, tc.lang); got != tc.want6 {
			t.Errorf("%s 6-digit: %q, want %q", tc.lang, got, tc.want6)
		}
		if got := Number("12345", tc.lang); got != "12345" {
			t.Fatalf("identifier changed: %q", got)
		}
	}
}

func TestDir(t *testing.T) {
	for _, tc := range []struct{ lang, want string }{
		{"ar", "rtl"},
		{"ar-EG", "rtl"},
		{"he", "rtl"},
		{"he-IL", "rtl"},
		{"iw", "rtl"},
		{"iw-IL", "rtl"},
		{"ru", "ltr"},
		{"ru-RU", "ltr"},
		{"pl", "ltr"},
		{"nl", "ltr"},
		{"tr", "ltr"},
		{"en", "ltr"},
		{"es", "ltr"},
		{"", "ltr"},
		{"unsupported", "ltr"},
	} {
		if got := Dir(tc.lang); got != tc.want {
			t.Errorf("Dir(%q) = %q, want %q", tc.lang, got, tc.want)
		}
	}
}
