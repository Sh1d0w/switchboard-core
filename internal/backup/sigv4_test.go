package backup

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// AWS's published SigV4 test suite (aws-sig-v4-test-suite, as shipped in botocore's
// tests/unit/auth/aws4_testsuite): credentials AKIDEXAMPLE /
// wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY, region us-east-1, service "service",
// 2015-08-30T12:36:00Z. Expected values are the suite's .creq and .authz files verbatim.
func TestSigV4Suite(t *testing.T) {
	s := signer{accessKey: "AKIDEXAMPLE", secretKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", region: "us-east-1", service: "service"}
	at := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	cases := []struct {
		name, method, url, body, ctype, creq, sig string
	}{
		{"get-vanilla", "GET", "https://example.amazonaws.com/", "", "",
			"GET\n/\n\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			"5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"},
		{"get-vanilla-query-order-key-case", "GET", "https://example.amazonaws.com/?Param2=value2&Param1=value1", "", "",
			"GET\n/\nParam1=value1&Param2=value2\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			"b97d918cfa904a5beff61c982a1b6f458b799221646efd99d3219ec94cdf2500"},
		{"get-utf8", "GET", "https://example.amazonaws.com/ሴ", "", "",
			"GET\n/%E1%88%B4\n\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\nhost;x-amz-date\ne3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
			"8318018e0b0f223aa2bbf98705b62bb787dc9c0e678f255a891fd03141be5d85"},
		{"post-x-www-form-urlencoded", "POST", "https://example.amazonaws.com/", "Param1=value1", "application/x-www-form-urlencoded",
			"POST\n/\n\ncontent-type:application/x-www-form-urlencoded\nhost:example.amazonaws.com\nx-amz-date:20150830T123600Z\n\ncontent-type;host;x-amz-date\n9095672bbd1f56dfc5b65f3e153adc8731a4a654192329106275f4c7b24d0b6e",
			"ff11897932ad3f4e8b18135d722051e5ac45fc38421b1da7b9d196a0fe09473a"},
	}
	for _, c := range cases {
		req, err := http.NewRequest(c.method, c.url, strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		if c.ctype != "" {
			req.Header.Set("Content-Type", c.ctype)
		}
		payload := hexSHA([]byte(c.body))
		s.sign(req, payload, at)
		creq, _ := canonicalRequest(req, payload)
		if creq != c.creq {
			t.Errorf("%s: canonical request\n%s\nwant\n%s", c.name, creq, c.creq)
		}
		auth := req.Header.Get("Authorization")
		if !strings.HasSuffix(auth, "Signature="+c.sig) || !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=") {
			t.Errorf("%s: %s\nwant signature %s", c.name, auth, c.sig)
		}
	}
}

func TestURIEncode(t *testing.T) {
	if got := uriEncodePath("/b/pre fix/a+b$c~d"); got != "/b/pre%20fix/a%2Bb%24c~d" {
		t.Fatal(got)
	}
	if got := uriEncode("a/b=c", true); got != "a%2Fb%3Dc" {
		t.Fatal(got)
	}
}
