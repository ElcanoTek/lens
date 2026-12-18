# Dashboard languages

Lens supports English, Spanish, Portuguese, German, French, Italian, Hindi,
Bengali, Ukrainian, Simplified Chinese, Japanese, Korean, Russian, Arabic,
Hebrew, Polish, Dutch and Turkish in its dashboard, file actions, run monitor,
custom-category editor, sign-out page and browser error messages. Choose
**English**, **Español**, **Português**, **Deutsch**, **Français**,
**Italiano**, **हिन्दी**, **বাংলা**, **Українська**, **中文**, **日本語**,
**한국어**, **Русский**, **العربية**, **עברית**, **Polski**, **Nederlands** or
**Türkçe** in the header and apply the selection. Portuguese uses Brazilian
terminology. Arabic and Hebrew render with right-to-left (`dir="rtl"`) layout.

An explicit `?lang=en|es|pt|de|fr|it|hi|bn|uk|zh|ja|ko|ru|ar|he|pl|nl|tr` takes precedence over the browser's saved choice,
then its preferred languages, then English. Regional tags such as `es-MX` and
`pt-BR` select the corresponding base language, and the legacy Hebrew tag `iw`
normalizes to `he`. Browser preferences use the
shared `elcano.language` localStorage key. A host-only, HttpOnly, SameSite=Lax `elcano_language` cookie (Secure on HTTPS) lets the server render subsequent pages
and action messages in the same language. Storage being disabled does not
prevent explicit links or the native language form from working.

The sign-out form carries the current language through Lens to Auth, and an
already signed-in visit to Login retains it when returning to the dashboard.
Both paths work when the browser cannot save its display preference.
Central sign-in also keeps the explicit language in the vetted, signed return
path. Callback errors recover it only from a live transaction with matching
state; invalid transactions use the ordinary request-language fallback.
Unrelated return-query fields remain byte-for-byte unchanged.

Lens accepts Auth's `ui_locales` hint after `lang` and before the cookie. It
forwards `lang` on local/legacy sign-in navigation and `ui_locales` on central
Auth's authorization request. Locale selection never changes the callback URL,
login state, nonce, PKCE verifier, session cookies or CSRF validation. The
preference cookie is not shared across domains.

Owned UI messages live in `internal/i18n/locales/{es,pt,de,fr,it,hi,bn,uk,zh,ja,ko,ru,ar,he,pl,nl,tr}.json`, keyed by the
English source. Go templates use `tr`; owned browser scripts use `LensI18n.text`
and the HTML-escaping `LensI18n.html`. Use complete messages and explicit
singular/plural forms, preserve every `{0}` argument, and format presentation
numbers and dates for the selected locale. Catalogued diagnostics with printf
arguments are translated only at the browser boundary; captured file names and
model IDs remain opaque.

The CLI, machine API fields, persisted jobs/progress, output CSV headers,
taxonomy, user category definitions, provider model names and log contents
retain their original meaning and bytes. Language changes do not translate
customer data or alter model instructions. New UI strings require reviewed
Spanish and Portuguese translations. Run `make ci`; Go tests cover catalog
slots, language resolution, rendered pages, persistence and authentication
handoff. When Node is available, the tests also execute the shipped language
script to check preference priority and HTML escaping. Review dashboard,
category editor, monitor and sign-out interactions on mobile and desktop in all
three languages before changing their markup.
