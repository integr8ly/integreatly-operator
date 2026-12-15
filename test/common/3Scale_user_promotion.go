package common

import (
	goctx "context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/headzoo/surf"
	brow "github.com/headzoo/surf/browser"
	rhmiv1alpha1 "github.com/integr8ly/integreatly-operator/api/v1alpha1"
	"github.com/integr8ly/integreatly-operator/test/resources"
	. "github.com/onsi/ginkgo/v2"
	"k8s.io/apimachinery/pkg/util/wait"
)

func Test3ScaleUserPromotion(t TestingTB, ctx *TestingContext) {
	// To run this testcase for multiple test-users, set USER_NUMBERS to a string
	// in a "1,2,3" format
	userNumbers := os.Getenv("USER_NUMBERS")
	testUserNumbers := strings.Split(userNumbers, ",")

	if userNumbers == "" {
		t.Logf("env var USER_NUMBERS was not set, defaulting to 1")
		testUserNumbers = []string{"1"}
	}
	var (
		developerUsers     []string
		dedicatedAdminUser = fmt.Sprintf("%v%02d", defaultDedicatedAdminName, 1)
	)
	for _, numberString := range testUserNumbers {
		number, err := strconv.Atoi(numberString)
		if err != nil {
			t.Fatalf("`USER_NUMBERS` env variable doesn't have the proper format (e.g. '1,2,3') %v", err)
		}
		developerUsers = append(developerUsers, fmt.Sprintf("%v%02d", DefaultTestUserName, number))
	}

	if err := createTestingIDP(t, goctx.TODO(), ctx.Client, ctx.KubeConfig, ctx.SelfSignedCerts); err != nil {
		t.Fatalf("error while creating testing idp: %v", err)
	}

	// get console master url
	rhmi, err := GetRHMI(ctx.Client, true)
	if err != nil {
		t.Fatalf("error getting RHMI CR: %v", err)
	}

	// Get the 3Scale host url from the rhmi status
	host := rhmi.Status.Stages[rhmiv1alpha1.InstallStage].Products[rhmiv1alpha1.Product3Scale].Host
	if host == "" {
		host = fmt.Sprintf("https://3scale-admin.%v", rhmi.Spec.RoutingSubdomain)
	}

	keycloakHost := rhmi.Status.Stages[rhmiv1alpha1.InstallStage].Products[rhmiv1alpha1.ProductRHSSO].Host

	if keycloakHost == "" {
		t.Fatalf("Failed to retrieve keycloak host from RHMI CR: %v", rhmi)
	}

	redirectUrl := fmt.Sprintf("%v/p/admin/dashboard", host)

	httpClient, err := NewTestingHTTPClient(ctx.KubeConfig)
	if err != nil {
		t.Fatal(err)
	}

	// H07-only login path (keeps shared loginToThreeScale unchanged for other tests).
	err = loginToThreeScaleH07(t, host, dedicatedAdminUser, TestingIdpPassword, TestingIDPRealm, httpClient)
	if err != nil {
		t.Fatalf("Failed to log into 3Scale: %v", err)
	}

	err = waitForUserToBecome3ScaleAdmin(t, ctx, host, threescaleLoginUser)
	if err != nil {
		t.Fatalf("timout asserting 3scale user, %s, is admin for performing test: %s", threescaleLoginUser, err)
	}

	tsClient := resources.NewThreeScaleAPIClient(host, keycloakHost, redirectUrl, httpClient, ctx.Client, t)

	for _, developerUser := range developerUsers {
		t.Logf("Trying to log into 3scale for user: %s", developerUser)
		loginTo3ScaleAsDeveloper(t, developerUser, host, ctx)

		userId, err := tsClient.GetUserId(developerUser)
		if err != nil || userId == "" {
			t.Fatal("Failed to retrieve user id for ", developerUser, "userId: ", userId, err)
		}

		err = tsClient.SetUserAsAdmin(developerUser, fmt.Sprintf("%v@example.com", developerUser), userId)
		if err != nil {
			t.Fatal("Failed to set user as admin ", err)
		}

		// TODO: Waiting an arbitrary amount of time to verify that a 3Scale reconcile was complete
		// and did not result in reverting the promotion of test-user to admin
		// Change this when https://issues.redhat.com/browse/INTLY-7770 implemented
		err = wait.PollUntilContextTimeout(goctx.TODO(), time.Second*350, time.Minute*7, false, func(ctx goctx.Context) (done bool, err error) {

			isAdmin, err := tsClient.VerifyUserIsAdmin(userId)
			if err != nil {
				t.Fatal("Error attempting to verify that the user is an admin ", err)
			}
			if !isAdmin {
				t.Fatal("User reverted from admin back to member")
			}

			return true, nil
		})
		if err != nil {
			t.Fatal("Failed to verify that the user is an admin ", err)
		}
	}

}

// Login as a developer and create a separate HTTP client. This will mimic what would happen in reality
// i.e. 2 users using separate browsers.
func loginTo3ScaleAsDeveloper(t TestingTB, user string, host string, ctx *TestingContext) {

	httpClient, err := NewTestingHTTPClient(ctx.KubeConfig)
	if err != nil {
		t.Fatal(err)
	}

	err = loginToThreeScaleH07(t, host, user, TestingIdpPassword, TestingIDPRealm, httpClient)
	if err != nil {
		t.Fatalf("Failed to log into 3Scale: %v", err)
	}
}

// loginToThreeScaleH07 is H07-only. It hardens OpenShift IDP selection for OCP 4.22+
// (/login?then=... / PatternFly) without changing shared loginToThreeScale used by other tests.
// Set TEST_DEBUG=1 for numbered STEP logs.
func loginToThreeScaleH07(t TestingTB, tsHost, username, password string, idp string, client *http.Client) error {
	By("Login to 3Scale")
	const provisioningAccountTxt = "Your account is being provisioned"

	parsedURL, err := url.Parse(tsHost)
	if err != nil {
		return fmt.Errorf("failed to parse three scale url %s: %s", parsedURL, err)
	}
	if parsedURL.Scheme == "" {
		tsHost = fmt.Sprintf("https://%s", tsHost)
	}

	tsLoginURL := fmt.Sprintf("%v/p/login", tsHost)
	tsDashboardURL := fmt.Sprintf("%v/%s", tsHost, threeScaleDashboardURI)
	t.Logf("Attempting to open threescale login page with url: %s", tsLoginURL)

	clintBrowser := surf.NewBrowser()
	clintBrowser.SetCookieJar(client.Jar)
	clintBrowser.SetTransport(client.Transport)
	clintBrowser.SetAttribute(brow.FollowRedirects, true)

	h07DebugStep(t, 1, 6, "open 3scale login")
	By("Open 3Scale login page")
	if err = clintBrowser.Open(tsLoginURL); err != nil {
		return fmt.Errorf("failed to open browser url: %w", err)
	}
	By("Check if user authenticated")
	if isUserAuthenticated(clintBrowser, tsDashboardURL) {
		h07DebugStep(t, 6, 6, "already authenticated")
		return nil
	}

	h07DebugStep(t, 2, 6, "authenticate through RHSSO")
	By("Authenticate through RHSSO")
	if err = authenticateThroughRHSSO(clintBrowser); err != nil {
		t.Logf("response %s", clintBrowser.Body())
		return err
	}
	By("Check if user authenticated")
	if isUserAuthenticated(clintBrowser, tsDashboardURL) {
		h07DebugStep(t, 6, 6, "already authenticated after RHSSO")
		return nil
	}

	By("Select the testing IDP to authenticate through RHSSO")
	selectIDPURL := clintBrowser.Url().String()
	h07DebugStep(t, 3, 6, "select IDP %s", idp)
	if err = selectIDPForH07(clintBrowser, idp); err != nil {
		return err
	}
	By("Check if user authenticated")
	if isUserAuthenticated(clintBrowser, tsDashboardURL) {
		h07DebugStep(t, 6, 6, "already authenticated after IDP select")
		return nil
	}

	By("Submit login form for testing IDP")
	h07DebugStep(t, 4, 6, "submit login form for %s", username)
	// Only re-open the picker URL when the Keycloak form is not already present.
	if !h07OnIDPLoginForm(clintBrowser) {
		t.Logf("Keycloak login form not present yet; re-opening IDP selection URL %s", selectIDPURL)
		if err = clintBrowser.Open(selectIDPURL); err != nil {
			return fmt.Errorf("failed to open selectIDPURL url: %w", err)
		}
	}
	if err = submitOpenshiftLoginForH07(clintBrowser, username, password, idp, t); err != nil {
		return fmt.Errorf("failed to submit the openshift oauth login: %w", err)
	}
	By("Check if user authenticated after submitting RHSSO login form")
	if isUserAuthenticated(clintBrowser, tsDashboardURL) {
		h07DebugStep(t, 6, 6, "authenticated after form submit")
		return nil
	}

	By("Wait until account is provisioned and user is authenticated in 3Scale")
	h07DebugStep(t, 5, 6, "wait for authdelay / account provisioning")
	err = wait.PollUntilContextTimeout(goctx.TODO(), time.Second*5, time.Minute*8, false, func(ctx goctx.Context) (done bool, err error) {
		if os.Getenv("TEST_DEBUG") == "1" {
			t.Logf("STEP 5/6: still provisioning path=%s status=%d", clintBrowser.Url().RequestURI(), clintBrowser.StatusCode())
		}

		if clintBrowser.StatusCode() == 502 {
			t.Logf("Unexpected error: URL - %s status - %v", clintBrowser.Url().String(), clintBrowser.StatusCode())
			if err := clintBrowser.Open(tsDashboardURL); err != nil {
				return false, fmt.Errorf("failed to open dashboard url: %w", err)
			}
			if clintBrowser.Url().String() == tsLoginURL {
				if err = authenticateThroughRHSSO(clintBrowser); err != nil {
					return false, err
				}
				if isUserAuthenticated(clintBrowser, tsDashboardURL) {
					return true, nil
				}
				if err = selectIDPForH07(clintBrowser, idp); err != nil {
					return false, err
				}
				if isUserAuthenticated(clintBrowser, tsDashboardURL) {
					return true, nil
				}
				if h07OnIDPLoginForm(clintBrowser) {
					if submitErr := submitOpenshiftLoginForH07(clintBrowser, username, password, idp, t); submitErr != nil {
						t.Logf("retry submit after 502 recovery failed: %v", submitErr)
					}
				}
			}
		}

		if isUserAuthenticated(clintBrowser, tsDashboardURL) {
			return true, nil
		}

		clintBrowser.Find(fmt.Sprintf("h1:contains('%s')", provisioningAccountTxt)).Each(func(index int, s *goquery.Selection) {
			clintBrowser.Dom().Find("meta").Each(func(index int, s *goquery.Selection) {
				val, exist := s.Attr("content")
				if !exist {
					return
				}
				contentValue := strings.Split(val, ";")
				if len(contentValue) == 0 {
					return
				}
				if openErr := clintBrowser.Open(contentValue[1]); openErr != nil {
					t.Logf("open new URL error: %v", openErr)
					return
				}
				if os.Getenv("TEST_DEBUG") == "1" {
					t.Logf("STEP 5/6: meta refresh -> %s", clintBrowser.Url().RequestURI())
				}
			})
		})

		if clintBrowser.StatusCode() != 200 {
			t.Logf("request status code %v", clintBrowser.StatusCode())
		}
		return isUserAuthenticated(clintBrowser, tsDashboardURL), nil
	})

	if err != nil {
		By("Try open 3Scale dashboard")
		h07DebugStep(t, 6, 6, "provision timed out; try dashboard")
		_ = clintBrowser.Open(tsDashboardURL)
		if !isUserAuthenticated(clintBrowser, tsDashboardURL) {
			return fmt.Errorf("Account was not provisioned: %w", err)
		}
	}

	h07DebugStep(t, 6, 6, "login succeeded")
	return nil
}

func h07DebugStep(t TestingTB, step, total int, format string, args ...interface{}) {
	if os.Getenv("TEST_DEBUG") != "1" {
		return
	}
	t.Logf("STEP %d/%d: %s", step, total, fmt.Sprintf(format, args...))
}

func h07OnIDPLoginForm(browser *brow.Browser) bool {
	_, err := h07FindLoginForm(browser)
	return err == nil
}

// h07OnThreeScaleLanding is true when IDP selection (or an existing session) already
// reached the 3scale dashboard/onboarding page — same URL check as isUserAuthenticated.
func h07OnThreeScaleLanding(browser *brow.Browser) bool {
	if browser.Url() == nil {
		return false
	}
	uri := browser.Url().RequestURI()
	return strings.Contains(uri, threeScaleDashboardURI) || strings.Contains(uri, threeScaleOnboardingURI)
}

// h07IDPSelectDone is true when IDP selection can stop: either the Keycloak login
// form is present, or navigation already completed login to 3scale.
func h07IDPSelectDone(browser *brow.Browser) bool {
	return h07OnIDPLoginForm(browser) || h07OnThreeScaleLanding(browser)
}

func h07FindLoginForm(browser *brow.Browser) (brow.Submittable, error) {
	selectors := []string{
		"#kc-form-login",
		"form#kc-form-login",
		"form[action*='authenticate']",
		"form[id*='kc-form']",
	}
	var lastErr error
	for _, sel := range selectors {
		form, err := browser.Form(sel)
		if err == nil {
			return form, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("Form not found matching expr '#kc-form-login'")
	}
	return nil, lastErr
}

// selectIDPForH07 hardens IDP selection for OCP 4.22+ without changing shared helpers.
// Success means either the Keycloak login form is ready, or navigation already landed on 3scale
// (existing IDP session) so the caller can treat the user as authenticated.
func selectIDPForH07(browser *brow.Browser, idp string) error {
	if h07IDPSelectDone(browser) {
		return nil
	}

	browser.Find("noscript").Each(func(i int, selection *goquery.Selection) {
		selection.SetHtml(selection.Text())
	})

	idpSelectors := []string{
		fmt.Sprintf("a[href*='idp=%s']", idp),
		fmt.Sprintf("a:contains('%s')", idp),
		fmt.Sprintf("a[title*='%s']", idp),
		"a.pf-m-primary",
		"a.pf-v5-c-button.pf-m-primary",
		"a.pf-v6-c-button.pf-m-primary",
	}
	var clickErr error
	for _, sel := range idpSelectors {
		if clickErr = browser.Click(sel); clickErr == nil {
			if h07IDPSelectDone(browser) {
				return nil
			}
			if browser.Url() != nil && strings.Contains(browser.Url().Path, "/login") {
				continue
			}
		}
	}

	if openErr := resources.OpenIDPLinkByScanningAnchors(browser, idp); openErr == nil {
		if h07IDPSelectDone(browser) {
			return nil
		}
	} else if clickErr == nil {
		clickErr = openErr
	}

	if navErr := navigateAuthorizeWithIDPForH07(browser, idp); navErr == nil {
		if h07IDPSelectDone(browser) {
			return nil
		}
		if browser.Url() != nil && strings.Contains(browser.Url().Path, "/realms/"+idp+"/") {
			return nil
		}
		navErr = fmt.Errorf("navigated with idp=%s but login form not found at %s", idp, browser.Url().String())
		if clickErr == nil {
			clickErr = navErr
		}
	}

	if browser.Url() != nil && strings.Contains(browser.Url().Path, "/realms/"+idp+"/") {
		return nil
	}
	if h07OnThreeScaleLanding(browser) {
		return nil
	}
	if clickErr == nil {
		clickErr = fmt.Errorf("identity provider %q not selected", idp)
	}
	return fmt.Errorf("selectIDPForH07(): failed to select identity provider %q on %s: %w", idp, browser.Url().String(), clickErr)
}

func navigateAuthorizeWithIDPForH07(browser *brow.Browser, idp string) error {
	current := browser.Url()
	if current == nil {
		return fmt.Errorf("browser has no current URL")
	}
	target := *current
	if then := current.Query().Get("then"); then != "" {
		parsedThen, err := url.Parse(then)
		if err != nil {
			return fmt.Errorf("failed to parse then param %q: %w", then, err)
		}
		resolved := current.ResolveReference(parsedThen)
		target = *resolved
	}
	if !strings.Contains(target.Path, "/oauth/authorize") && !strings.Contains(current.Path, "/login") {
		return fmt.Errorf("cannot derive authorize URL from %s", current.String())
	}
	if !strings.Contains(target.Path, "/oauth/authorize") {
		target.Path = "/oauth/authorize"
		target.RawQuery = current.RawQuery
	}
	q := target.Query()
	q.Set("idp", idp)
	target.RawQuery = q.Encode()
	return browser.Open(target.String())
}

func submitOpenshiftLoginForH07(browser *brow.Browser, username, password, idp string, t TestingTB) error {
	const openshiftConsoleSubdomain = "oauth-openshift."

	if err := selectIDPForH07(browser, idp); err != nil {
		return err
	}
	// Existing IDP session can land on 3scale with no login form to submit.
	if h07OnThreeScaleLanding(browser) {
		return nil
	}

	loginForm, err := h07FindLoginForm(browser)
	if err != nil && browser.Url() != nil {
		_ = browser.Open(browser.Url().String())
		loginForm, err = h07FindLoginForm(browser)
	}
	if err != nil {
		if selErr := selectIDPForH07(browser, idp); selErr == nil {
			if h07OnThreeScaleLanding(browser) {
				return nil
			}
			loginForm, err = h07FindLoginForm(browser)
		}
	}
	if err != nil {
		body := browser.Body()
		if len(body) > 300 {
			body = body[:300]
		}
		return fmt.Errorf("failed to get login form from oauth proxy screen at %s (body: %s): %w", browser.Url().String(), body, err)
	}
	if err = loginForm.Input("username", username); err != nil {
		return fmt.Errorf("failed to set username on oauth proxy form: %w", err)
	}
	if err = loginForm.Input("password", password); err != nil {
		return fmt.Errorf("failed to set password on oauth proxy form: %w", err)
	}
	if err = loginForm.Submit(); err != nil {
		return fmt.Errorf("failed to submit login form on oauth proxy screen: %w", err)
	}
	if strings.Contains(browser.Url().Host, openshiftConsoleSubdomain) {
		if permissionsForm, err := browser.Form("[action=approve]"); err == nil {
			if err = permissionsForm.Submit(); err != nil {
				return fmt.Errorf("failed to submit acceptance button for permissions: %w", err)
			}
		}
	}
	return nil
}
