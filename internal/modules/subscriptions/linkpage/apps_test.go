package linkpage

import (
	"slices"
	"strings"
	"testing"
)

func TestShelvesDeepLinksValidationAndPlatform(t *testing.T) {
	const testURL, testTitle, encTitle, encURL = "https://p.example.com/s/AbC-123_xyz", "Семья мама", "%D0%A1%D0%B5%D0%BC%D1%8C%D1%8F%20%D0%BC%D0%B0%D0%BC%D0%B0", "https%3A%2F%2Fp.example.com%2Fs%2FAbC-123_xyz"
	byName, wantOrder, wantShelves := map[string]*App{}, []Platform{IOS, Android, MacOS, Windows, Linux, TV}, map[Platform]string{
		IOS: "Shadowrocket Hiddify INCY Happ", Android: "Happ Hiddify v2rayNG", MacOS: "Shadowrocket Hiddify Happ",
		Windows: "Hiddify Happ", Linux: "Hiddify Happ", TV: "Shadowrocket Happ v2rayNG",
	}
	for i, sh := range Shelves {
		var names []string
		for _, o := range sh.Offers {
			byName[o.App.Name], names = o.App, append(names, o.App.Name)
			if len(o.Downloads) == 0 || o.Manual.RU == "" || slices.ContainsFunc(o.Downloads, func(d Download) bool { return !strings.HasPrefix(d.URL, "https://") }) {
				t.Errorf("%s on %s", o.App.Name, sh.Platform)
			}
		}
		if sh.Platform != wantOrder[i] || sh.DeepLinks != (sh.Platform != TV) || strings.Join(names, " ") != wantShelves[sh.Platform] {
			t.Errorf("%s: deep=%v %v", sh.Platform, sh.DeepLinks, names)
		}
	}
	for name, want := range map[string]string{
		"Happ": "happ://add/" + testURL, "Hiddify": "hiddify://import/" + testURL, "INCY": "incy://import/" + testURL,
		"v2rayNG":      "intent://install-sub?url=" + encURL + "#" + encTitle + "#Intent;scheme=v2rayng;package=com.v2ray.ang;S.browser_fallback_url=https%3A%2F%2Fgithub.com%2F2dust%2Fv2rayNG%2Freleases%2Flatest;end",
		"Shadowrocket": "shadowrocket://add/sub://aHR0cHM6Ly9wLmV4YW1wbGUuY29tL3MvQWJDLTEyM194eXo=?remark=" + encTitle,
	} {
		if app := byName[name]; app == nil || !app.HasImport() || app.Import(testURL, testTitle) != want {
			t.Errorf("%s: %q", name, app.Import(testURL, testTitle))
		}
	}
	good := string(appsYAML)
	if shelves, err := load([]byte(strings.Replace(good, `, import: "incy://import/{{.URL}}"}`, "}", 1))); err != nil || !slices.ContainsFunc(shelves[0].Offers, func(o Offer) bool {
		return o.App.Name == "INCY" && !o.App.HasImport() && o.App.Import(testURL, testTitle) == ""
	}) {
		t.Fatalf("INCY no-import: %v", err)
	}
	for what, c := range map[string][3]string{
		"unknown app": {"- app: incy", "- app: nope", "ios, nope: no such app"}, "unknown field": {"  incy: {name: INCY,", "  incy: {nme: INCY,", "field nme not found"},
		"broken deep link": {"incy://import/{{.URL}}", "incy://import/{{.Link}}", "app incy: import"}, "unknown func": {"incy://import/{{.URL}}", "incy://import/{{hex .URL}}", "app incy: import"},
		"note no ru": {`ru: "Есть и в российском App Store."`, `ru: ""`, "ios, incy: the note needs both en and ru"}, "label no en": {`apk: {en: "APK file",`, `apk: {en: "",`, "apk: needs both en and ru"},
		"unknown label": {"{label: testflight,", "{label: tf,", `label "tf": no such label`}, "unknown manual": {"manual: tv", "manual: telly", `manual "telly": no such manual`},
		"plain http": {`"https://testflight.apple.com`, `"http://testflight.apple.com`, "is not an https URL"}, "dup plat": {"- platform: linux", "- platform: windows", "platform windows: twice"},
		"unknown plat": {"- platform: tv", "- platform: tvos", `platform "tvos": not one of`}, "missing plat": {"- platform: tv", "- platform: tvos", "platform tv: missing"},
	} {
		if _, err := load([]byte(strings.Replace(good, c[0], c[1], 1))); err == nil || !strings.Contains(err.Error(), c[2]) {
			t.Errorf("%s: %v", what, err)
		}
	}
	for ua, want := range map[string]Platform{
		"Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 Safari/604.1": IOS, "Mozilla/5.0 (iPad; CPU OS 17_4 like Mac OS X) AppleWebKit/605.1.15 CriOS/124.0": IOS,
		"Mozilla/5.0 (Linux; Android 14; Pixel 8) Chrome/129.0.0.0 Mobile Safari/537.36": Android, "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/129.0.0.0 Safari/537.36": Windows,
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Version/18.0 Safari/605.1.15": MacOS, "Mozilla/5.0 (X11; Linux x86_64; rv:131.0) Firefox/131.0": Linux,
		"Mozilla/5.0 (X11; Ubuntu; Linux x86_64; rv:131.0) Firefox/131.0": Linux, "Mozilla/5.0 (X11; CrOS x86_64 14541.0.0) Chrome/129.0.0.0": Android,
		"Mozilla/5.0 (SMART-TV; Linux; Tizen 6.0) SamsungBrowser/4.0": TV, "Mozilla/5.0 (Web0S; Linux/SmartTV) Chrome/79.0": TV,
		"Mozilla/5.0 (Linux; Android 9; AFTMM Build/PS7633) Chrome/120.0": TV, "Mozilla/5.0 (Linux; Android 12; BRAVIA 4K VH2) Chrome/120.0": TV, "Mozilla/5.0": IOS, "": IOS,
	} {
		if PlatformOf(ua) != want {
			t.Errorf("%q: %s", ua, PlatformOf(ua))
		}
	}
}
