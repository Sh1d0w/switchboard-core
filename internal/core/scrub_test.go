package core

import (
	"math/rand"
	"strings"
	"testing"
)

// The fake secrets here are made at run time from their pieces, so the secret scan (gitleaks)
// reads no token in the source.

// fakeToken is n characters of alphabet, the same for the same seed.
func fakeToken(seed int64, n int, alphabet string) string {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(b)
}

const (
	alnum   = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	upperNo = "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b64url  = alnum + "-_"
)

func TestScrubSecretsFindsSecrets(t *testing.T) {
	random := fakeToken(1, 40, alnum)
	pemHead, pemTail := "-----BEGIN "+"RSA PRIVATE KEY-----", "-----END "+"RSA PRIVATE KEY-----"
	pemBody := fakeToken(2, 64, alnum+"+/") + "\n" + fakeToken(3, 64, alnum+"+/")
	jwt := "ey" + "J" + fakeToken(4, 20, alnum) + "." + "ey" + "J" + fakeToken(5, 30, alnum) + "." + fakeToken(6, 43, b64url)
	for _, c := range []struct {
		name, in, want string
	}{
		{"anthropic", "key sk-" + "ant-api03-" + fakeToken(7, 90, b64url) + " end", "key sk-ant-••• end"},
		{"claude setup-token", "paste sk-" + "ant-oat01-" + fakeToken(60, 95, b64url) + " end", "paste sk-ant-••• end"},
		{"openrouter", "SK=sk-" + "or-v1-" + fakeToken(8, 64, "0123456789abcdef"), "SK=sk-or-•••"},
		{"openai project", `"sk-` + `proj-` + fakeToken(9, 48, b64url) + `"`, `"sk-proj-•••"`},
		{"plain sk", "sk-" + fakeToken(10, 48, alnum), "sk-•••"},
		{"github classic", "token ghp_" + fakeToken(11, 36, alnum), "token ghp_•••"},
		{"github app", "x-access-token ghs_" + fakeToken(12, 36, alnum) + ".", "x-access-token ghs_•••."},
		{"github oauth", "gho_" + fakeToken(13, 36, alnum), "gho_•••"},
		{"github user", "ghu_" + fakeToken(14, 36, alnum), "ghu_•••"},
		{"github refresh", "ghr_" + fakeToken(15, 76, alnum), "ghr_•••"},
		{"github fine-grained", "github_pat_" + fakeToken(16, 82, alnum+"_"), "github_pat_•••"},
		{"gitlab", "glpat-" + fakeToken(17, 20, b64url), "glpat-•••"},
		{"slack bot", "xoxb-" + fakeToken(18, 12, "0123456789") + "-" + fakeToken(19, 24, alnum), "xoxb-•••"},
		{"slack user", "xoxp-" + fakeToken(20, 40, alnum+"-"), "xoxp-•••"},
		{"aws access key", "aws_access_key_id AKIA" + fakeToken(21, 16, upperNo) + " x", "aws_access_key_id AKIA••• x"},
		{"aws session key", "ASIA" + fakeToken(22, 16, upperNo), "ASIA•••"},
		{"google", "key=AIza" + fakeToken(23, 35, b64url), "key=AIza•••"},
		{"pem block", "key:\n" + pemHead + "\n" + pemBody + "\n" + pemTail + "\ndone", "key:\n" + pemHead + "•••\ndone"},
		{"pem in json", `{"k":"` + pemHead + `\n` + strings.ReplaceAll(pemBody, "\n", `\n`) + `\n` + pemTail + `\n"}`, `{"k":"` + pemHead + `•••\n"}`},
		{"pem cut short", pemHead + "\n" + pemBody, pemHead + "•••"},
		{"openssh key", "-----BEGIN " + "OPENSSH PRIVATE KEY-----\n" + pemBody + "\n-----END " + "OPENSSH PRIVATE KEY-----", "-----BEGIN " + "OPENSSH PRIVATE KEY-----•••"},
		{"jwt", "cookie=" + jwt + "; Path=/", "cookie=•••; Path=/"},
		{"authorization header", "Authorization: Bearer " + fakeToken(24, 30, b64url), "Authorization: Bearer •••"},
		{"authorization basic", "authorization: Basic " + fakeToken(25, 24, alnum) + "==", "authorization: Basic •••"},
		{"authorization json", `{"Authorization": "token ` + fakeToken(26, 20, alnum) + `"}`, `{"Authorization": "token •••"}`},
		{"bearer alone", "curl -H 'X: Bearer " + fakeToken(27, 18, "abcdef") + "9'", "curl -H 'X: Bearer •••'"},
		{"url password", "remote https://oauth2:" + fakeToken(28, 12, "abcdefghijk") + "@git.example.org/a.git", "remote https://oauth2:•••@git.example.org/a.git"},
		{"url query token", "GET /cb?code=x&access_token=" + fakeToken(29, 10, "abcdefgh") + "&state=y", "GET /cb?code=x&access_token=•••&state=y"},
		{"env password", "DB_PASSWORD=" + fakeToken(30, 10, "abcdefgh"), "DB_PASSWORD=•••"},
		{"env token", "export GITHUB_TOKEN=" + fakeToken(31, 10, "abcdefgh"), "export GITHUB_TOKEN=•••"},
		{"env secret", "CLIENT_SECRET = '" + fakeToken(32, 10, "abcdefgh") + "'", "CLIENT_SECRET = '•••'"},
		{"api key yaml", "api_key: " + fakeToken(33, 10, "abcdefgh"), "api_key: •••"},
		{"api key header", "x-api-key: " + fakeToken(34, 10, "abcdefgh"), "x-api-key: •••"},
		{"json token", `{"refresh_token":"` + fakeToken(35, 10, "abcdefgh") + `","n":1}`, `{"refresh_token":"•••","n":1}`},
		{"passphrase", "passphrase=" + fakeToken(36, 8, "abcdefgh"), "passphrase=•••"},
		{"secret key", "DJANGO_SECRET_KEY=" + fakeToken(41, 10, "abcdefgh"), "DJANGO_SECRET_KEY=•••"},
		{"signing key", "signing-key: " + fakeToken(42, 10, "abcdefgh"), "signing-key: •••"},
		{"authorization, no scheme", "Authorization: " + fakeToken(43, 12, "abcdefgh") + "7", "Authorization: •••"},
		{"authorization, another scheme", "Authorization: ApiKey " + fakeToken(49, 12, "abcdefgh") + "7", "Authorization: ApiKey •••"},
		{"password in capitals", "PASSWORD=" + strings.ToUpper(fakeToken(54, 9, "abcdefgh")), "PASSWORD=•••"},
		{"authorization, no scheme, long", "authorization=" + fakeToken(44, 24, "abcdefgh"), "authorization=•••"},
		{"random beside a module hash", "h1:" + fakeToken(45, 43, alnum) + "= and " + random, "h1:" + fakeToken(45, 43, alnum) + "= and •••"},
		{"random token", "value " + random + " end", "value ••• end"},
		{"random base64url", "k=" + fakeToken(37, 22, alnum) + "-" + fakeToken(38, 20, alnum), "k=•••"},
		{"random in a path", "/cache/" + random + "/x", "/cache/•••/x"},
		{"two in one", "ghp_" + fakeToken(39, 36, alnum) + " and glpat-" + fakeToken(40, 20, alnum), "ghp_••• and glpat-•••"},
	} {
		if got := ScrubSecrets(c.in); got != c.want {
			t.Errorf("%s:\n in   %q\n got  %q\n want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestScrubSecretsLeavesOrdinaryText(t *testing.T) {
	for _, s := range []string{
		"",
		"the build failed: 3 tests, see the log above",
		"commit 9f2c1e7b3a4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f by someone",
		"image sha256:" + strings.Repeat("0123456789abcdef", 4),
		"ghcr.io/sh1d0w/base@sha256:" + strings.Repeat("a1b2c3d4", 8),
		"chat 3f2a9c1b-7e4d-4c5b-9a8f-1e2d3c4b5a69 stopped",
		"model pv_a8d80dffd4/unsloth/Qwen4-35B-A3B-GGUF answered",
		"DeepSeek-R1-Distill-Qwen-32B-GGUF-Q4KM-Instruct-Preview",
		"unsloth-Qwen3-Coder-480B-A35B-Instruct-GGUF",
		"--- FAIL: TestOperatorFeedPostRefusesLinksAndDomains2 (0.01s)",
		"/home/user/Work/tries/operator-core-plumbing/internal/core/scrub_test.go:42",
		"https://github.com/Sh1d0w/switchboard-core/pull/123",
		"https://github.com:443/a/b",
		"usage: 5000 input tokens, token: 1234, max_tokens=4096",
		"token_type: bearer; expires_in: 3600",
		"OAuth uses Bearer authentication for this server",
		"the secret is set (scope chat)",
		"authorization: invalid_grant", "Authorization: required", "authorization: denied for this user",
		"refresh token: expired", "the token: revoked.", "secret=true", "api_key: null", "password: required",
		"missing secret: GITHUB_TOKEN", "set API_KEY=OPENAI_API_KEY in the project",
		"golang.org/x/mod v0.21.0 h1:" + fakeToken(46, 43, alnum) + "=",
		"golang.org/x/mod v0.21.0/go.mod h1:" + fakeToken(47, 4, alnum) + "/" + fakeToken(48, 38, alnum) + "=",
		"secrets: 3, tokens: 12",
		"risk-assessment-of-the-new-container-placement",
		"task-0123456789abcdef0123456789abcdef",
		"ghp_ is GitHub's prefix, AKIA is AWS's, sk- is OpenAI's",
		"AKIA" + "1234",
		"eyJhbGciOi is how a JWT starts",
		"-----BEGIN " + "CERTIFICATE-----\nshort lines\n-----END " + "CERTIFICATE-----",
		"base64 of a short text: aGVsbG8gd29ybGQ=",
		"ABCDEFGHIJKLMNOPQRSTUVWXYZABCDEFGHIJKL",
		"0123456789012345678901234567890123456789",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"•••", "password: •••", "ghp_•••",
		"listening on http://127.0.0.1:7777 (data /var/lib/switchboard)",
		"Ünïcödé text, emoji-free, with ‘quotes’ — and dashes",
	} {
		if got := ScrubSecrets(s); got != s {
			t.Errorf("changed ordinary text:\n in  %q\n got %q", s, got)
		}
	}
}

// Random tokens of any alphabet a key uses are scrubbed nearly always (the shape test lets a few
// through: it must not take model names and words).
func TestScrubSecretsRandomTokens(t *testing.T) {
	for _, a := range []struct {
		name, alphabet string
		n              int
	}{{"base62", alnum, 32}, {"base62 long", alnum, 64}, {"base64url", b64url, 43}, {"base64", alnum + "+", 44}} {
		missed := 0
		for i := 0; i < 500; i++ {
			tok := fakeToken(int64(1000+i), a.n, a.alphabet)
			if ScrubSecrets("x "+tok+" y") == "x "+tok+" y" {
				missed++
			}
		}
		if missed > 40 {
			t.Errorf("%s: %d of 500 random tokens left", a.name, missed)
		}
	}
}

func TestScrubSecretsIdempotent(t *testing.T) {
	in := "a ghp_" + fakeToken(50, 36, alnum) + " b password=" + fakeToken(51, 9, "xyz") + " c AKIA" + fakeToken(52, 16, upperNo) +
		" https://u:" + fakeToken(53, 8, "pqrs") + "@h/x"
	once := ScrubSecrets(in)
	if strings.Count(once, secretMark) != 4 {
		t.Fatalf("scrubbed %q", once)
	}
	if twice := ScrubSecrets(once); twice != once {
		t.Errorf("not idempotent:\n %q\n %q", once, twice)
	}
}

// Switchboard's own secret shapes: the bootstrap secret, a device token, a machine token, a
// vault key and a pairing code are scrubbed; the dates and numbers that resemble a pairing
// code are not.
func TestScrubSecretsSwitchboardShapes(t *testing.T) {
	vk := VaultKeyText(make([]byte, 32))
	mt := "sbm_" + strings.Repeat("ab", 32)
	for _, c := range []struct{ name, in, want string }{
		{"bootstrap", "secret: " + NewBootstrapSecret() + "!", "secret: SBO-•••!"},
		{"device token", "Bearer " + NewDeviceToken(), "Bearer sbd_•••"},
		{"machine token", "token=" + mt, "token=sbm_•••"},
		{"vault key", "key " + vk + " here", "key sbvk1-••• here"},
		{"pairing code", "code: 3F7K-9M2Q", "code: •••"},
	} {
		if got := ScrubSecrets(c.in); got != c.want {
			t.Errorf("%s: %q → %q, want %q", c.name, c.in, got, c.want)
		}
	}
	for _, keep := range []string{"release 2026-1216", "size 1234-5678", "a 550e8400-e29b-41d4-a716-446655440000 uuid"} {
		if got := ScrubSecrets(keep); got != keep {
			t.Errorf("left alone: %q → %q", keep, got)
		}
	}
	// ordinary uppercase hyphenated words that fit a pairing code's shape are left alone (a
	// code's halves each hold a letter and the whole a digit), and so are lowercase names of
	// the shape (precisions, test names: codes are shown uppercase, so a lowercase one
	// standing alone isn't taken for one); a code after its word in any case, and an
	// uppercase SBVK1 prefix, are still scrubbed
	for _, keep := range []string{"TEST-CASE", "DATA-SETS", "FAST-PATH", "NEXT-STEP", "DEAD-BEEF", "CAFE-BABE", "the release is DEAD-BEEF and the path is FAST-PATH",
		"fp16-bf16", "loading bf16-fp32 weights", "cast fp32-fp16", "tox -e py39-test", "web3-dapp", "pair with 3f7k-9m2q now"} {
		if got := ScrubSecrets(keep); got != keep {
			t.Errorf("changed ordinary text: %q → %q", keep, got)
		}
	}
	for _, c := range []struct{ name, in, want string }{
		{"lowercase code after its word", "code: 3f7k-9m2q", "code: •••"},
		{"code after its uppercase word", "CODE: 3F7K-9M2Q", "CODE: •••"},
		{"digitless code after its uppercase word", "CODE: ABCD-EFGH", "CODE: •••"},
		{"code after its mixed-case word", "Pairing CoDe = 3F7K-9M2Q", "Pairing CoDe = •••"},
		{"uppercase code standing alone", "pair with 3F7K-9M2Q now", "pair with ••• now"},
		{"uppercase vault key", "key SBVK1-AAAAA-BBBBB-CCCCC-DDDDD-EEEEE-FFFFF-GGGGG-HHHHH-JJJJJ-KKKKK-LLLLL here", "key SBVK1-••• here"},
		{"two codes one space apart", "paste 3F7K-9M2Q 8WQ4-2D7F now", "paste ••• ••• now"},
	} {
		if got := ScrubSecrets(c.in); got != c.want {
			t.Errorf("%s: %q → %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

// The pairing-code rules' prefilters: the standalone rule's regexp runs only on text with a '-'
// between an uppercase letter or a digit on each side, and the context rule's word is found in
// any case.
func TestScrubPairingCodePrefilters(t *testing.T) {
	for s, want := range map[string]bool{
		"3F7K-9M2Q": true, "x A-B y": true, "a 1-2": true, "-3F7K": false, "3F7K-": false,
		"fp16-bf16": false, "no dash here": false, "a - b": false, "f-9": false, "": false, "a-b-C-9": true,
	} {
		if got := hasCodeDash(s); got != want {
			t.Errorf("hasCodeDash(%q) = %v, want %v", s, got, want)
		}
	}
	for s, want := range map[string]bool{
		"code": true, "CODE": true, "Pairing Code": true, "cOdE:": true, "cod": false, "mode": false, "": false,
	} {
		if got := containsFoldASCII(s, "code"); got != want {
			t.Errorf("containsFoldASCII(%q, code) = %v, want %v", s, got, want)
		}
	}
}
