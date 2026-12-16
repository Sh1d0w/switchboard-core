package chatweb

import (
	"encoding/json"
	"io/fs"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/Sh1d0w/switchboard-core/images"
)

// The weights file is the chat image's own, byte for byte: with it, the browser's fonts
// resolve to the same faces at the same widths (browser spike S4).
func TestWeightsAreTheChatImages(t *testing.T) {
	base, err := fs.ReadFile(images.Files, "base/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	const head = "COPY <<'EOF' /etc/fonts/conf.d/60-switchboard-weights.conf\n"
	s := string(base)
	i := strings.Index(s, head)
	if i < 0 {
		t.Fatal("the base Dockerfile has no weights file")
	}
	body, _, ok := strings.Cut(s[i+len(head):], "\nEOF\n")
	if !ok {
		t.Fatal("the base Dockerfile's weights file has no end")
	}
	ours, err := fs.ReadFile(images.Browser, "browser/60-switchboard-weights.conf")
	if err != nil {
		t.Fatal(err)
	}
	if string(ours) != body+"\n" {
		t.Error("images/browser/60-switchboard-weights.conf differs from the base image's: copy it over")
	}
}

// policiesKnown are the policies Chrome for Testing 159 reported for the policy file, none
// unknown and none in error (browser spike S2, chrome://policy, evidence/s2-policy.txt; 56
// OK, 6 deprecated). A policy Chrome doesn't know is skipped without a word, so a new one
// joins this list only once chrome://policy of the pinned Chrome has shown it applied.
var policiesKnown = strings.Fields(`AIModeSettings AlternateErrorPagesEnabled AudioCaptureAllowed
AutofillAddressEnabled AutofillCreditCardEnabled BackgroundModeEnabled BrowserAddPersonEnabled
BrowserGuestModeEnabled BrowserSignin BuiltInAIAPIsEnabled BuiltInDnsClientEnabled ChromeVariations
ComponentUpdatesEnabled CreateThemesSettings DefaultBrowserSettingEnabled
DefaultFileSystemReadGuardSetting DefaultFileSystemWriteGuardSetting DefaultGeolocationSetting
DefaultLocalFontsSetting DefaultNotificationsSetting DefaultSensorsSetting DefaultSerialGuardSetting
DefaultWebBluetoothGuardSetting DefaultWebHidGuardSetting DefaultWebUsbGuardSetting
DevToolsGenAiSettings DnsOverHttpsMode DownloadDirectory DownloadRestrictions
ExtensionInstallBlocklist ExtensionSettings FeedbackSurveysEnabled GeminiSettings
GenAILocalFoundationalModelSettings HelpMeWriteSettings HttpsOnlyMode HttpsUpgradesEnabled
MetricsReportingEnabled NetworkPredictionOptions PasswordLeakDetectionEnabled PasswordManagerEnabled
PrivacySandboxAdMeasurementEnabled PrivacySandboxAdTopicsEnabled PrivacySandboxPromptEnabled
PrivacySandboxSiteEnabledAdsEnabled PromotionsEnabled PromptForDownloadLocation QuicAllowed
RemoteDebuggingAllowed SafeBrowsingProtectionLevel ScreenCaptureAllowed SearchSuggestEnabled
SpellCheckServiceEnabled SyncDisabled TabCompareSettings TranslateEnabled URLAllowlist URLBlocklist
UrlKeyedMetricsAllowed UserFeedbackAllowed VideoCaptureAllowed WebRtcIPHandling`)

func TestPolicyHasOnlyKnownPolicies(t *testing.T) {
	b, err := fs.ReadFile(images.Browser, "browser/policy.json")
	if err != nil {
		t.Fatal(err)
	}
	var p map[string]json.RawMessage
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for _, k := range policiesKnown {
		known[k] = true
	}
	var keys []string
	for k := range p {
		keys = append(keys, k)
		if !known[k] {
			t.Errorf("policy %s: not one the pinned Chrome was seen to apply", k)
		}
	}
	sort.Strings(keys)
	if len(keys) != len(policiesKnown) {
		t.Errorf("%d policies, want the %d known: %v", len(keys), len(policiesKnown), keys)
	}
	// What the unit relies on: no other page than the shared folder's from file:, downloads
	// into it without asking, the debugging port allowed (the launcher's start gate uses it)
	for k, want := range map[string]string{
		"URLBlocklist":              `["file://*"]`,
		"URLAllowlist":              `["file:///sb/browser/"]`,
		"DownloadDirectory":         `"/sb/browser/downloads"`,
		"PromptForDownloadLocation": `false`,
		"RemoteDebuggingAllowed":    `true`,
	} {
		if got := strings.Join(strings.Fields(string(p[k])), ""); got != want {
			t.Errorf("%s = %s, want %s", k, got, want)
		}
	}
}

// The browser's root starts from the same Debian as the VM's image (one digest to move).
func TestRootDebianIsTheVMs(t *testing.T) {
	re := regexp.MustCompile(`(?m)^ARG DEBIAN=(\S+)$`)
	vm, _ := fs.ReadFile(images.VM, "vm/Dockerfile")
	br, _ := fs.ReadFile(images.Browser, "browser/Dockerfile")
	a, b := re.FindSubmatch(vm), re.FindSubmatch(br)
	if a == nil || b == nil || string(a[1]) != string(b[1]) || !strings.Contains(string(b[1]), "@sha256:") {
		t.Errorf("the browser's Debian (%q) isn't the VM image's (%q), pinned by digest", b, a)
	}
}
