// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package consoleweb

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/mux"
	"github.com/spacemonkeygo/monkit/v3"
	"github.com/zeebo/errs"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"

	"storj.io/common/errs2"
	"storj.io/common/http/requestid"
	"storj.io/common/memory"
	"storj.io/common/storj"
	"storj.io/common/uuid"
	"storj.io/storj/private/web"
	"storj.io/storj/satellite/abtesting"
	"storj.io/storj/satellite/analytics"
	"storj.io/storj/satellite/console"
	"storj.io/storj/satellite/console/consoleauth"
	"storj.io/storj/satellite/console/consoleauth/csrf"
	"storj.io/storj/satellite/console/consoleauth/sso"
	"storj.io/storj/satellite/console/consoleservice"
	"storj.io/storj/satellite/console/consoleweb/consoleapi"
	"storj.io/storj/satellite/console/consoleweb/consoleapi/privateapi"
	"storj.io/storj/satellite/console/consoleweb/consolewebauth"
	"storj.io/storj/satellite/mailservice"
	"storj.io/storj/satellite/mailservice/hubspotmails"
	"storj.io/storj/satellite/oidc"
	"storj.io/storj/satellite/payments"
	"storj.io/storj/satellite/payments/paymentsconfig"
	"storj.io/storj/satellite/tenancy"
)

const (
	contentType     = "Content-Type"
	applicationJSON = "application/json"

	authErrorPath   = "/auth-error"
	rateLimitedPath = "/rate-limited"
)

var (
	// Error is satellite console error type.
	Error = errs.Class("consoleweb")

	mon = monkit.Package()
)

// Config contains configuration for console web server.
type Config struct {
	Address             string `help:"server address of the http api gateway and frontend app" devDefault:"127.0.0.1:0" releaseDefault:":10100" testDefault:"$HOST:0"`
	FrontendAddress     string `help:"server address of the front-end app" releaseDefault:":10200" devDefault:"127.0.0.1:0" testDefault:"$HOST:0"`
	FrontendEnable      bool   `help:"feature flag to toggle whether console back-end server should also serve front-end endpoints" default:"true"`
	BackendReverseProxy string `help:"the target URL of console back-end reverse proxy for local development when running a UI server" default:""`

	StaticDir string `help:"path to static resources" default:""`
	Watch     bool   `help:"whether to load templates on each request" default:"false" devDefault:"true"`

	AuthToken        string `help:"auth token needed for access to registration token creation endpoint" default:"" testDefault:"very-secret-token"`
	AuthTokenSecret  string `help:"secret used to sign auth tokens" releaseDefault:"" devDefault:"my-suppa-secret-key"`
	AuthCookieDomain string `help:"optional domain for cookies to use" default:""`

	ContactInfoURL                  string        `help:"url link to contacts page" default:"https://forum.storj.io"`
	ScheduleMeetingURL              string        `help:"url link to schedule a meeting with a storj representative" default:"https://www.storj.io/landing/get-in-touch"`
	ObjectMountTermsURL             string        `help:"url link to the Object Mount terms of service. Setting this will display it in the UI." default:""`
	LetUsKnowURL                    string        `help:"url link to let us know page" default:"https://storjlabs.atlassian.net/servicedesk/customer/portals"`
	SEO                             string        `help:"used to communicate with web crawlers and other web robots" default:"User-agent: *\nDisallow: \nDisallow: /cgi-bin/"`
	SatelliteName                   string        `help:"used to display at web satellite console" default:"Storj"`
	SatelliteOperator               string        `help:"name of organization which set up satellite" default:"Storj Labs" `
	TermsAndConditionsURL           string        `help:"url link to terms and conditions page" default:"https://www.storj.io/terms-of-service/"`
	AccountActivationRedirectURL    string        `help:"url link for account activation redirect" default:""`
	PartneredSatellites             Satellites    `help:"names and addresses of partnered satellites in JSON list format" default:"[{\"name\":\"US1\",\"address\":\"https://us1.storj.io\"},{\"name\":\"EU1\",\"address\":\"https://eu1.storj.io\"},{\"name\":\"AP1\",\"address\":\"https://ap1.storj.io\"}]"`
	GeneralRequestURL               string        `help:"url link to general request page" default:"https://supportdcs.storj.io/hc/en-us/requests/new?ticket_form_id=360000379291"`
	ProjectLimitsIncreaseRequestURL string        `help:"url link to project limit increase request page" default:"https://supportdcs.storj.io/hc/en-us/requests/new?ticket_form_id=360000683212"`
	GatewayCredentialsRequestURL    string        `help:"url link for gateway credentials requests" default:"https://auth.storjsatelliteshare.io" devDefault:"http://localhost:8000"`
	IsBetaSatellite                 bool          `help:"indicates if satellite is in beta" default:"false"`
	DocumentationURL                string        `help:"url link to documentation" default:"https://docs.storj.io/"`
	CouponCodeBillingUIEnabled      bool          `help:"indicates if user is allowed to add coupon codes to account from billing" default:"true"`
	LinksharingURL                  string        `help:"url link for linksharing requests within the application" default:"https://link.storjsatelliteshare.io" devDefault:"http://localhost:8001"`
	PublicLinksharingURL            string        `help:"url link for linksharing requests for external sharing" default:"https://link.storjshare.io" devDefault:"http://localhost:8001"`
	ComputeGatewayURL               string        `help:"url link for compute gateway requests" default:"" devDefault:"http://localhost:20300"`
	GeneratedAPIEnabled             bool          `help:"indicates if generated console api should be used" default:"true"`
	RestAPIKeysUIEnabled            bool          `help:"whether the rest API keys UI is enabled" default:"false"`
	RestAPIKeysDocLink              string        `help:"the link to the rest API keys documentation" default:""`
	OptionalSignupSuccessURL        string        `help:"optional url to external registration success page" default:""`
	HomepageURL                     string        `help:"url link to storj.io homepage" default:"https://www.storj.io"`
	ValdiSignUpURL                  string        `help:"url link to Valdi sign up page" default:""`
	CloudGpusEnabled                bool          `help:"whether to enable cloud GPU functionality" default:"false"`
	LimitIncreaseRequestEnabled     bool          `help:"whether to allow request limit increases directly from the UI" default:"false"`
	AllowedUsageReportDateRange     time.Duration `help:"allowed usage report request date range" default:"9360h"`
	EnableRegionTag                 bool          `help:"whether to show region tag in UI" default:"false"`
	EmissionImpactViewEnabled       bool          `help:"whether emission impact view should be shown" default:"true"`
	SegmentsUIEnabled               bool          `help:"whether segments UI should be shown in project dashboard" default:"true"`
	BucketLimitsUIEnabled           bool          `help:"whether bucket limits UI should be shown in project dashboard" default:"true"`
	DaysBeforeTrialEndNotification  int           `help:"days left before trial end notification" default:"3"`
	BadPasswordsFile                string        `help:"path to a local file with bad passwords list, empty path == skip check" default:""`
	NoLimitsUiEnabled               bool          `help:"whether to show unlimited-limits UI for pro users" default:"false"`
	DomainsPageEnabled              bool          `help:"whether domains page should be shown" default:"false"`
	ActiveSessionsViewEnabled       bool          `help:"whether active sessions table view should be shown" default:"false"`
	ObjectLockUIEnabled             bool          `help:"whether object lock UI should be shown, regardless of whether the feature is enabled" default:"true"`
	BucketVersioningUIEnabled       bool          `help:"whether bucket versioning UI should be shown, regardless of whether the feature is enabled" default:"true"`
	BucketEventingUIEnabled         bool          `help:"whether bucket eventing UI should be shown, regardless of whether the feature is enabled" default:"true"`
	CSRFProtectionEnabled           bool          `help:"whether CSRF protection is enabled for some of the endpoints" default:"false" testDefault:"false"`
	BillingStripeCheckoutEnabled    bool          `help:"whether billing stripe checkout feature is enabled" default:"false"`
	DownloadPrefixEnabled           bool          `help:"whether prefix (bucket/folder) download is enabled" default:"false"`
	ZipDownloadLimit                int           `help:"maximum number of objects allowed for a zip format download" default:"1000"`
	LiveCheckBadPasswords           bool          `help:"whether to check if provided password is in bad passwords list" default:"false"`
	UseGeneratedPrivateAPI          bool          `help:"whether to use generated private API" default:"false"`
	GhostSessionCheckEnabled        bool          `help:"whether to enable ghost session detection and notification" default:"false"`
	GhostSessionCacheLimit          int           `help:"maximum number of ghost session email timestamps to keep in memory" default:"10000"`

	OauthCodeExpiry         time.Duration `help:"how long oauth authorization codes are issued for" default:"10m"`
	OauthAccessTokenExpiry  time.Duration `help:"how long oauth access tokens are issued for" default:"24h"`
	OauthRefreshTokenExpiry time.Duration `help:"how long oauth refresh tokens are issued for" default:"720h"`

	BodySizeLimit memory.Size `help:"The maximum body size allowed to be received by the API" default:"100.00 KB"`

	// CSP configs
	CSPEnabled       bool   `help:"indicates if Content Security Policy is enabled" devDefault:"false" releaseDefault:"true"`
	FrameAncestors   string `help:"allow domains to embed the satellite in a frame, space separated" default:"tardigrade.io storj.io"`
	ImgSrcSuffix     string `help:"additional values for Content Security Policy img-src, space separated" default:"*.tardigradeshare.io *.storjshare.io *.storjsatelliteshare.io"`
	ConnectSrcSuffix string `help:"additional values for Content Security Policy connect-src, space separated" default:"*.tardigradeshare.io *.storjshare.io *.storjapi.io *.storjsatelliteshare.io"`
	MediaSrcSuffix   string `help:"additional values for Content Security Policy media-src, space separated" default:"*.tardigradeshare.io *.storjshare.io *.storjsatelliteshare.io"`
	ObjectSrcSuffix  string `help:"additional values for Content Security Policy object-src, space separated" default:"*.tardigradeshare.io *.storjshare.io *.storjsatelliteshare.io"`

	// RateLimit defines the configuration for the IP and userID rate limiters.
	RateLimit web.RateLimiterConfig
	// AddCardRateLimiter defines the configuration for the AddCard rate limiter.
	AddCardRateLimiter AddCardRateLimiterConfig

	ABTesting abtesting.Config

	console.Config
}

// LoginURL returns the login URL for the console.
func (c *Config) LoginURL() (string, error) {
	return url.JoinPath(c.ExternalAddress, "login")
}

// SupportURL returns the support URL for the console.
func (c *Config) SupportURL() string {
	return c.GeneralRequestURL
}

// Server represents console web server.
//
// architecture: Endpoint
type Server struct {
	log *zap.Logger

	config             Config
	service            *console.Service
	consoleService     *consoleservice.Service // this is a duplicate of service, but should replace it in the future.
	mailService        *mailservice.Service
	hubspotMailService *hubspotmails.Service
	analytics          *analytics.Service
	abTesting          *abtesting.Service
	csrfService        *csrf.Service

	listener           net.Listener
	server             http.Server
	router             *mux.Router
	cookieAuth         *consolewebauth.CookieAuth
	ipRateLimiter      *web.RateLimiter
	userIDRateLimiter  *web.RateLimiter
	addCardRateLimiter *web.RateLimiter
	nodeURL            storj.NodeURL

	tenantHostnameMap map[string]string

	stripePublicKey                 string
	neededTokenPaymentConfirmations int
	depositBonusRate                int64

	AnalyticsConfig analytics.Config

	minimumChargeConfig      paymentsconfig.MinimumChargeConfig
	usagePrices              payments.ProjectUsagePriceModel
	legacyPricingUserAgents  []string
	optOutFreezeOptedOutOnly bool

	errorTemplate *template.Template

	// ghostSessionEmailSent tracks when ghost session emails were last sent to users.
	// Key: userID, Value: timestamp of last email sent
	ghostSessionEmailSent  map[uuid.UUID]time.Time
	ghostSessionEmailMutex sync.Mutex

	entitlementsEnabled   bool
	ssoEnabled            bool
	primaryAuthProvider   string
	ssoService            *sso.Service
	productPriceSummaries []string
}

// NewServer creates new instance of console server.
func NewServer(logger *zap.Logger, config Config, service *console.Service, consoleService *consoleservice.Service, oidcService *oidc.Service,
	mailService *mailservice.Service, hubspotMailService *hubspotmails.Service, analytics *analytics.Service, abTesting *abtesting.Service,
	accountFreezeService *console.AccountFreezeService, ssoService *sso.Service, csrfService *csrf.Service, listener net.Listener,
	stripePublicKey string, neededTokenPaymentConfirmations int, depositBonusRate int64, nodeURL storj.NodeURL,
	analyticsConfig analytics.Config,
	minimumChargeConfig paymentsconfig.MinimumChargeConfig, usagePrices payments.ProjectUsagePriceModel, pps ProductPriceSummaries,
	legacyPricingUserAgents []string, entitlementsEnabled bool, ssoEnabled bool, optOutFreezeOptedOutOnly bool) *Server {
	initAdditionalMimeTypes()

	server := Server{
		log:                             logger,
		config:                          config,
		listener:                        listener,
		service:                         service,
		consoleService:                  consoleService,
		mailService:                     mailService,
		hubspotMailService:              hubspotMailService,
		analytics:                       analytics,
		abTesting:                       abTesting,
		csrfService:                     csrfService,
		stripePublicKey:                 stripePublicKey,
		neededTokenPaymentConfirmations: neededTokenPaymentConfirmations,
		depositBonusRate:                depositBonusRate,
		ipRateLimiter:                   web.NewIPRateLimiter(config.RateLimit, logger),
		userIDRateLimiter:               NewUserIDRateLimiter(config.RateLimit, logger),
		addCardRateLimiter:              NewAddCardRateLimiter(config.AddCardRateLimiter, logger),
		nodeURL:                         nodeURL,
		AnalyticsConfig:                 analyticsConfig,
		minimumChargeConfig:             minimumChargeConfig,
		usagePrices:                     usagePrices,
		legacyPricingUserAgents:         legacyPricingUserAgents,
		optOutFreezeOptedOutOnly:        optOutFreezeOptedOutOnly,
		ghostSessionEmailSent:           make(map[uuid.UUID]time.Time),
		entitlementsEnabled:             entitlementsEnabled,
		ssoEnabled:                      ssoEnabled,
		ssoService:                      ssoService,
		productPriceSummaries:           pps,
	}

	if ssoEnabled {
		server.primaryAuthProvider = ssoService.PrimaryAuthProvider()
	}

	logger.Debug("Starting Satellite Console server.", zap.Stringer("address", server.listener.Addr()))

	server.cookieAuth = consolewebauth.NewCookieAuth(consolewebauth.CookieSettings{
		Name: "_tokenKey",
		Path: "/",
	}, consolewebauth.CookieSettings{
		Name: "sso_state",
		Path: "/",
	}, consolewebauth.CookieSettings{
		Name: "sso_email_token",
		Path: "/",
	}, consolewebauth.CookieSettings{
		Name: "sso_link_token",
		Path: "/",
	}, consolewebauth.CookieSettings{
		Name: "_session_expiry",
		Path: "/",
	}, consolewebauth.CookieSettings{
		Name: "sso_pkce_verifier",
		Path: "/",
	}, consolewebauth.CookieSettings{
		Name: "sso_nonce",
		Path: "/",
	}, server.config.AuthCookieDomain)

	if server.config.ExternalAddress != "" {
		if !strings.HasSuffix(server.config.ExternalAddress, "/") {
			server.config.ExternalAddress += "/"
		}
	} else {
		server.config.ExternalAddress = "http://" + server.listener.Addr().String() + "/"
	}

	if server.config.AccountActivationRedirectURL == "" {
		server.config.AccountActivationRedirectURL = server.config.ExternalAddress + "login?activated=true"
	}

	router := mux.NewRouter()
	server.router = router
	// N.B. This middleware has to be the first one because it has to be called
	// the earliest in the HTTP chain.
	router.Use(newTraceRequestMiddleware(logger, router))

	// Use SingleWhiteLabel tenant ID as default when enabled.
	defaultTenantID := ""
	if config.SingleWhiteLabel.Enabled() {
		if config.SingleWhiteLabel.TenantID == "" {
			panic("SingleWhiteLabel is enabled but TenantID is not set")
		}
		defaultTenantID = config.SingleWhiteLabel.TenantID
	}
	server.tenantHostnameMap = make(map[string]string)
	router.Use(tenancy.Middleware(server.tenantHostnameMap, defaultTenantID))
	router.Use(requestid.AddToContext)
	// by default, set Cache-Control=no-store for all requests
	// if requests should be cached (e.g. static assets), the cache control header can be overridden
	router.Use(cacheNoStoreMiddleware)

	// limit body size
	router.Use(newBodyLimiterMiddleware(logger.Named("body-limiter-middleware"), config.BodySizeLimit))

	if server.config.GeneratedAPIEnabled {
		consoleapi.NewProjectManagement(logger, mon, server.service, router, &apiAuth{&server})
		consoleapi.NewAPIKeyManagement(logger, mon, server.service, router, &apiAuth{&server})
		consoleapi.NewBucketManagement(logger, mon, server.service, router, &apiAuth{&server})
		consoleapi.NewAccessGrantManagement(logger, mon, server.service, router, &apiAuth{&server})
		consoleapi.NewUserManagement(logger, mon, server.service, router, &apiAuth{&server})
	}

	if server.config.UseGeneratedPrivateAPI {
		privateapi.NewAuthManagement(logger, mon, server.consoleService.Users(), router, &apiCORS{&server}, &apiAuth{&server})
		privateapi.NewAccessGrantManagement(logger, mon, server.service, router, &apiCORS{&server}, &apiAuth{&server})
		privateapi.NewBucketManagement(logger, mon, server.service, router, &apiCORS{&server}, &apiAuth{&server})
	}

	router.Handle("/api/v0/config", server.withCORS(http.HandlerFunc(server.frontendConfigHandler)))
	router.Handle("/api/v0/config/branding", server.withCORS(http.HandlerFunc(server.getBranding)))
	router.Handle("/api/v0/{kind}-config/{partner}", server.withCORS(http.HandlerFunc(server.partnerUIConfigHandler)))
	router.HandleFunc("/registrationToken/", server.createRegistrationTokenHandler)
	router.HandleFunc("/robots.txt", server.seoHandler)

	projectsController := consoleapi.NewProjects(logger, service)
	projectsRouter := router.PathPrefix("/api/v0/projects").Subrouter()
	projectsRouter.Use(server.withCORS)
	projectsRouter.Use(server.withAuth)
	projectsRouter.Handle("", http.HandlerFunc(projectsController.GetUserProjects)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("", server.withCSRFProtection(http.HandlerFunc(projectsController.CreateProject))).Methods(http.MethodPost, http.MethodOptions)
	projectsRouter.Handle("/{id}", server.withCSRFProtection(http.HandlerFunc(projectsController.UpdateProject))).Methods(http.MethodPatch, http.MethodOptions)
	projectsRouter.Handle("/{id}", server.withCSRFProtection(http.HandlerFunc(projectsController.DeleteProject))).Methods(http.MethodDelete, http.MethodOptions)
	projectsRouter.Handle("/{id}/limits", server.withCSRFProtection(http.HandlerFunc(projectsController.UpdateUserSpecifiedLimits))).Methods(http.MethodPatch, http.MethodOptions)
	projectsRouter.Handle("/{id}/notifications", server.withCSRFProtection(http.HandlerFunc(projectsController.UpdateProjectNotificationFlags))).Methods(http.MethodPatch, http.MethodOptions)
	projectsRouter.Handle("/{id}/limit-increase", http.HandlerFunc(projectsController.RequestLimitIncrease)).Methods(http.MethodPost, http.MethodOptions)
	projectsRouter.Handle("/{id}/members", server.withCSRFProtection(http.HandlerFunc(projectsController.DeleteMembersAndInvitations))).Methods(http.MethodDelete, http.MethodOptions)
	projectsRouter.Handle("/{id}/salt", http.HandlerFunc(projectsController.GetSalt)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("/{id}/members", http.HandlerFunc(projectsController.GetMembersAndInvitations)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("/{id}/members/{memberID}", server.withCSRFProtection(http.HandlerFunc(projectsController.UpdateMemberRole))).Methods(http.MethodPatch, http.MethodOptions)
	projectsRouter.Handle("/{id}/members/{memberID}", http.HandlerFunc(projectsController.GetMember)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("/{id}/invite/{email}", server.withCSRFProtection(server.userIDRateLimiter.Limit(http.HandlerFunc(projectsController.InviteUser)))).Methods(http.MethodPost, http.MethodOptions)
	projectsRouter.Handle("/{id}/reinvite", server.withCSRFProtection(server.userIDRateLimiter.Limit(http.HandlerFunc(projectsController.ReinviteUsers)))).Methods(http.MethodPost, http.MethodOptions)
	projectsRouter.Handle("/{id}/invite-link", http.HandlerFunc(projectsController.GetInviteLink)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("/{id}/emission", http.HandlerFunc(projectsController.GetEmissionImpact)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("/{id}/config", http.HandlerFunc(projectsController.GetConfig)).Methods(http.MethodGet, http.MethodOptions)
	if entitlementsEnabled {
		projectsRouter.Handle("/{id}/migrate-pricing", server.withCSRFProtection(http.HandlerFunc(projectsController.MigratePricing))).Methods(http.MethodPost, http.MethodOptions)
	}

	projectsRouter.Handle("/invitations", http.HandlerFunc(projectsController.GetUserInvitations)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("/invitations/{id}/respond", server.withCSRFProtection(http.HandlerFunc(projectsController.RespondToInvitation))).Methods(http.MethodPost, http.MethodOptions)

	usageLimitsController := consoleapi.NewUsageLimits(logger, service, server.config.AllowedUsageReportDateRange)
	projectsRouter.Handle("/{id}/usage-limits", http.HandlerFunc(usageLimitsController.ProjectUsageLimits)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("/usage-limits", http.HandlerFunc(usageLimitsController.TotalUsageLimits)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("/{id}/daily-usage", http.HandlerFunc(usageLimitsController.DailyUsage)).Methods(http.MethodGet, http.MethodOptions)
	projectsRouter.Handle("/usage-report", server.userIDRateLimiter.Limit(http.HandlerFunc(usageLimitsController.UsageReport))).Methods(http.MethodGet, http.MethodOptions)

	if server.config.CloudGpusEnabled {
		valdiController := consoleapi.NewValdi(logger, service)
		valdiRouter := router.PathPrefix("/api/v0/valdi").Subrouter()
		valdiRouter.Use(server.withCORS)
		valdiRouter.Use(server.withAuth)
		valdiRouter.Handle("/api-keys/{project-id}", server.userIDRateLimiter.Limit(http.HandlerFunc(valdiController.GetAPIKey))).Methods(http.MethodGet, http.MethodOptions)
	}

	badPasswords, badPasswordsEncoded, err := server.loadBadPasswords()
	if err != nil {
		server.log.Error("unable to load bad passwords list", zap.Error(err))
	}

	authController := consoleapi.NewAuth(
		logger, service, accountFreezeService, mailService, server.cookieAuth, server.analytics, ssoService,
		csrfService, config.SatelliteName, server.config.ExternalAddress, config.LetUsKnowURL,
		config.TermsAndConditionsURL, config.ContactInfoURL, config.GeneralRequestURL,
		config.SignupActivationCodeEnabled, config.MemberAccountsEnabled, badPasswords,
		badPasswordsEncoded, config.ValidAnnouncementNames, config.SingleWhiteLabel, config.PartnerAdminEmailMapping,
		server.ssoEnabled, server.primaryAuthProvider,
	)
	authRouter := router.PathPrefix("/api/v0/auth").Subrouter()
	authRouter.Use(server.withCORS)

	// DEPRECATED if server.config.UseGeneratedPrivateAPI == true.
	authRouter.Handle("/account", server.withAuth(http.HandlerFunc(authController.GetAccount))).Methods(http.MethodGet, http.MethodOptions)
	authRouter.Handle("/account", server.withCSRFProtection(server.withAuth(http.HandlerFunc(authController.UpdateAccount)))).Methods(http.MethodPatch, http.MethodOptions)
	authRouter.Handle("/account", server.withCSRFProtection(server.withAuth(http.HandlerFunc(authController.DeleteAccount)))).Methods(http.MethodDelete, http.MethodOptions)
	authRouter.Handle("/account/setup", server.withCSRFProtection(server.withAuth(http.HandlerFunc(authController.SetupAccount)))).Methods(http.MethodPatch, http.MethodOptions)
	authRouter.Handle("/account/change-password", server.withCSRFProtection(server.withAuth(server.userIDRateLimiter.Limit(http.HandlerFunc(authController.ChangePassword))))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/account/settings", server.withAuth(http.HandlerFunc(authController.GetUserSettings))).Methods(http.MethodGet, http.MethodOptions)
	authRouter.Handle("/account/settings", server.withCSRFProtection(server.withAuth(http.HandlerFunc(authController.SetUserSettings)))).Methods(http.MethodPatch, http.MethodOptions)
	authRouter.Handle("/account/onboarding", server.withCSRFProtection(server.withAuth(http.HandlerFunc(authController.SetOnboardingStatus)))).Methods(http.MethodPatch, http.MethodOptions)
	authRouter.Handle("/mfa/enable", server.withCSRFProtection(server.withAuth(server.userIDRateLimiter.Limit(http.HandlerFunc(authController.EnableUserMFA))))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/mfa/disable", server.withCSRFProtection(server.withAuth(server.userIDRateLimiter.Limit(http.HandlerFunc(authController.DisableUserMFA))))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/mfa/generate-secret-key", server.withCSRFProtection(server.withAuth(http.HandlerFunc(authController.GenerateMFASecretKey)))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/mfa/regenerate-recovery-codes", server.withCSRFProtection(server.withAuth(server.userIDRateLimiter.Limit(http.HandlerFunc(authController.RegenerateMFARecoveryCodes))))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/logout", server.withAuth(http.HandlerFunc(authController.Logout))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/token", server.withCSRFProtection(server.ipRateLimiter.Limit(http.HandlerFunc(authController.Token)))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/token-by-api-key", server.ipRateLimiter.Limit(http.HandlerFunc(authController.TokenByAPIKey))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/bad-passwords", server.ipRateLimiter.Limit(http.HandlerFunc(authController.GetBadPasswords))).Methods(http.MethodGet, http.MethodOptions)
	authRouter.Handle("/register", server.ipRateLimiter.Limit(http.HandlerFunc(authController.Register))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/code-activation", server.ipRateLimiter.Limit(http.HandlerFunc(authController.ActivateAccount))).Methods(http.MethodPatch, http.MethodOptions)
	authRouter.Handle("/forgot-password", server.ipRateLimiter.Limit(http.HandlerFunc(authController.ForgotPassword))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/resend-email", server.ipRateLimiter.Limit(http.HandlerFunc(authController.ResendEmail))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/reset-password", server.ipRateLimiter.Limit(http.HandlerFunc(authController.ResetPassword))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/refresh-session", server.withCSRFProtection(server.withAuth(http.HandlerFunc(authController.RefreshSession)))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/sessions", server.withAuth(http.HandlerFunc(authController.GetActiveSessions))).Methods(http.MethodGet, http.MethodOptions)
	authRouter.Handle("/invalidate-session/{id}", server.withCSRFProtection(server.withAuth(http.HandlerFunc(authController.InvalidateSessionByID)))).Methods(http.MethodPost, http.MethodOptions)
	authRouter.Handle("/limit-increase", server.withAuth(http.HandlerFunc(authController.RequestLimitIncrease))).Methods(http.MethodPatch, http.MethodOptions)
	authRouter.Handle("/change-email", server.withCSRFProtection(server.withAuth(http.HandlerFunc(authController.ChangeEmail)))).Methods(http.MethodPost, http.MethodOptions)

	domainsController := consoleapi.NewDomains(logger, service, config.DomainsPageEnabled)
	domainsRouter := router.PathPrefix("/api/v0/domains").Subrouter()
	domainsRouter.Use(server.withCORS)
	domainsRouter.Use(server.withAuth)
	domainsRouter.Handle("/check-dns", http.HandlerFunc(domainsController.CheckDNSRecords)).Methods(http.MethodPost, http.MethodOptions)
	domainsRouter.Handle("/project/{projectID}", server.withCSRFProtection(http.HandlerFunc(domainsController.CreateDomain))).Methods(http.MethodPost, http.MethodOptions)
	domainsRouter.Handle("/project/{projectID}", server.withCSRFProtection(http.HandlerFunc(domainsController.DeleteDomain))).Methods(http.MethodDelete, http.MethodOptions)
	domainsRouter.Handle("/project/{projectID}/paged", http.HandlerFunc(domainsController.GetProjectDomains)).Methods(http.MethodGet, http.MethodOptions)
	domainsRouter.Handle("/project/{projectID}/names", http.HandlerFunc(domainsController.GetProjectAllDomainNames)).Methods(http.MethodGet, http.MethodOptions)

	if config.ABTesting.Enabled {
		abController := consoleapi.NewABTesting(logger, abTesting)
		abRouter := router.PathPrefix("/api/v0/ab").Subrouter()
		abRouter.Use(server.withCORS)
		abRouter.Use(server.withAuth)
		abRouter.Handle("/values", http.HandlerFunc(abController.GetABValues)).Methods(http.MethodGet, http.MethodOptions)
		abRouter.Handle("/hit/{action}", http.HandlerFunc(abController.SendHit)).Methods(http.MethodPost, http.MethodOptions)
	}

	if config.BillingFeaturesEnabled {
		paymentController := consoleapi.NewPayments(logger, service, accountFreezeService)
		paymentsRouter := router.PathPrefix("/api/v0/payments").Subrouter()
		paymentsRouter.Use(server.withCORS)
		paymentsRouter.Use(server.withAuth)

		allowedRoutes := []string{"/api/v0/payments/account"} // var partners can still setup stripe account
		varBlocker := newVarBlockerMiddleWare(&server, config.VarPartners, allowedRoutes)
		paymentsRouter.Use(varBlocker.withVarBlocker)

		paymentsRouter.Handle("/attempt-payments", server.withCSRFProtection(server.userIDRateLimiter.Limit(http.HandlerFunc(paymentController.TriggerAttemptPayment)))).Methods(http.MethodPost, http.MethodOptions)
		paymentsRouter.Handle("/payment-methods", server.withCSRFProtection(server.addCardRateLimiter.Limit(http.HandlerFunc(paymentController.AddCardByPaymentMethodID)))).Methods(http.MethodPost, http.MethodOptions)
		paymentsRouter.Handle("/cards", server.withCSRFProtection(server.addCardRateLimiter.Limit(http.HandlerFunc(paymentController.AddCreditCard)))).Methods(http.MethodPost, http.MethodOptions)
		paymentsRouter.Handle("/cards", server.withCSRFProtection(http.HandlerFunc(paymentController.UpdateCreditCard))).Methods(http.MethodPut, http.MethodOptions)
		paymentsRouter.Handle("/cards", server.withCSRFProtection(http.HandlerFunc(paymentController.MakeCreditCardDefault))).Methods(http.MethodPatch, http.MethodOptions)
		paymentsRouter.HandleFunc("/cards", paymentController.ListCreditCards).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.Handle("/cards/{cardId}", server.withCSRFProtection(http.HandlerFunc(paymentController.RemoveCreditCard))).Methods(http.MethodDelete, http.MethodOptions)
		paymentsRouter.HandleFunc("/account/product-charges", paymentController.ProductCharges).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/account/balance", paymentController.AccountBalance).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/account/billing-information", paymentController.GetBillingInformation).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.Handle("/account/billing-address", server.withCSRFProtection(http.HandlerFunc(paymentController.SaveBillingAddress))).Methods(http.MethodPatch, http.MethodOptions)
		paymentsRouter.Handle("/account/tax-ids", server.withCSRFProtection(http.HandlerFunc(paymentController.AddTaxID))).Methods(http.MethodPost, http.MethodOptions)
		paymentsRouter.Handle("/account/invoice-reference", server.withCSRFProtection(http.HandlerFunc(paymentController.AddInvoiceReference))).Methods(http.MethodPost, http.MethodOptions)
		paymentsRouter.Handle("/account/tax-ids/{taxID}", server.withCSRFProtection(http.HandlerFunc(paymentController.RemoveTaxID))).Methods(http.MethodDelete, http.MethodOptions)
		paymentsRouter.Handle("/account", server.withCSRFProtection(http.HandlerFunc(paymentController.SetupAccount))).Methods(http.MethodPost, http.MethodOptions)
		paymentsRouter.HandleFunc("/wallet", paymentController.GetWallet).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.Handle("/wallet", server.withCSRFProtection(http.HandlerFunc(paymentController.ClaimWallet))).Methods(http.MethodPost, http.MethodOptions)
		paymentsRouter.HandleFunc("/wallet/payments", paymentController.WalletPayments).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/wallet/payments-with-confirmations", paymentController.WalletPaymentsWithConfirmations).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/billing-history", paymentController.BillingHistory).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/invoice-history", paymentController.InvoiceHistory).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/failed-invoice", paymentController.GetFailedInvoice).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.Handle("/coupon/apply", server.withCSRFProtection(server.userIDRateLimiter.Limit(http.HandlerFunc(paymentController.ApplyCouponCode)))).Methods(http.MethodPatch, http.MethodOptions)
		paymentsRouter.HandleFunc("/coupon", paymentController.GetCoupon).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/pricing", paymentController.GetProjectUsagePriceModel).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/placement-pricing", paymentController.GetPlacementPriceModel).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/countries", paymentController.GetTaxCountries).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.HandleFunc("/countries/{countryCode}/taxes", paymentController.GetCountryTaxes).Methods(http.MethodGet, http.MethodOptions)
		paymentsRouter.Handle("/purchase", server.withCSRFProtection(server.addCardRateLimiter.Limit(http.HandlerFunc(paymentController.Purchase)))).Methods(http.MethodPost, http.MethodOptions)
		paymentsRouter.Handle("/card-setup-secret", server.userIDRateLimiter.Limit(http.HandlerFunc(paymentController.GetCardSetupSecret))).Methods(http.MethodGet, http.MethodOptions)
		if config.MemberAccountsEnabled {
			paymentsRouter.Handle("/start-trial", server.withCSRFProtection(http.HandlerFunc(paymentController.StartFreeTrial))).Methods(http.MethodPost, http.MethodOptions)
		}
		if config.PricingPackagesEnabled {
			paymentsRouter.HandleFunc("/package-available", paymentController.PackageAvailable).Methods(http.MethodGet, http.MethodOptions)
		}
		if config.BillingStripeCheckoutEnabled {
			paymentsRouter.Handle("/add-funds", server.withCSRFProtection(server.userIDRateLimiter.Limit(http.HandlerFunc(paymentController.AddFunds)))).Methods(http.MethodPost, http.MethodOptions)
			paymentsRouter.Handle("/create-intent", server.withCSRFProtection(server.userIDRateLimiter.Limit(http.HandlerFunc(paymentController.CreateIntent)))).Methods(http.MethodPost, http.MethodOptions)
		}
		router.HandleFunc("/api/v0/payments/webhook", paymentController.HandleWebhookEvent).Methods(http.MethodPost, http.MethodOptions)
	}

	bucketsController := consoleapi.NewBuckets(logger, service)
	bucketsRouter := router.PathPrefix("/api/v0/buckets").Subrouter()
	bucketsRouter.Use(server.withCORS)
	bucketsRouter.Use(server.withAuth)
	bucketsRouter.HandleFunc("/bucket-names", bucketsController.AllBucketNames).Methods(http.MethodGet, http.MethodOptions)
	bucketsRouter.HandleFunc("/bucket-placements", bucketsController.GetBucketMetadata).Methods(http.MethodGet, http.MethodOptions)

	// This endpoint is deprecated. A project's available placement details are now added to the project config endpoint.
	// N.B. Keep this endpoint for some time to avoid errors in old console UI builds.
	bucketsRouter.HandleFunc("/placement-details", bucketsController.GetPlacementDetails).Methods(http.MethodGet, http.MethodOptions)

	bucketsRouter.HandleFunc("/bucket-metadata", bucketsController.GetBucketMetadata).Methods(http.MethodGet, http.MethodOptions)
	bucketsRouter.HandleFunc("/usage-totals", bucketsController.GetBucketTotals).Methods(http.MethodGet, http.MethodOptions)
	bucketsRouter.HandleFunc("/bucket-totals", bucketsController.GetSingleBucketTotals).Methods(http.MethodGet, http.MethodOptions)

	apiKeysController := consoleapi.NewAPIKeys(logger, service)
	apiKeysRouter := router.PathPrefix("/api/v0/api-keys").Subrouter()
	apiKeysRouter.Use(server.withCORS)
	apiKeysRouter.Use(server.withAuth)
	apiKeysRouter.Handle("/create/{projectID}", server.withCSRFProtection(http.HandlerFunc(apiKeysController.CreateAPIKey))).Methods(http.MethodPost, http.MethodOptions)
	apiKeysRouter.Handle("/delete-by-name", server.withCSRFProtection(http.HandlerFunc(apiKeysController.DeleteByNameAndProjectID))).Methods(http.MethodDelete, http.MethodOptions)
	apiKeysRouter.Handle("/delete-by-ids", server.withCSRFProtection(http.HandlerFunc(apiKeysController.DeleteByIDs))).Methods(http.MethodDelete, http.MethodOptions)
	apiKeysRouter.HandleFunc("/list-paged", apiKeysController.GetProjectAPIKeys).Methods(http.MethodGet, http.MethodOptions)
	apiKeysRouter.HandleFunc("/api-key-names", apiKeysController.GetAllAPIKeyNames).Methods(http.MethodGet, http.MethodOptions)

	if server.config.RestAPIKeysUIEnabled && server.config.UseNewRestKeysTable {
		restKeysController := consoleapi.NewRestAPIKeys(logger, service)
		restKeysRouter := router.PathPrefix("/api/v0/restkeys").Subrouter()
		restKeysRouter.Use(server.withCORS)
		restKeysRouter.Use(server.withAuth)
		restKeysRouter.Handle("", http.HandlerFunc(restKeysController.GetUserRestAPIKeys)).Methods(http.MethodGet, http.MethodOptions)
		restKeysRouter.Handle("", server.withCSRFProtection(http.HandlerFunc(restKeysController.CreateRestKey))).Methods(http.MethodPost, http.MethodOptions)
		restKeysRouter.Handle("", server.withCSRFProtection(http.HandlerFunc(restKeysController.RevokeRestKeys))).Methods(http.MethodDelete, http.MethodOptions)
	}

	analyticsController := consoleapi.NewAnalytics(logger, service, server.analytics)

	analyticsPath := "/api/v0/analytics"
	if analyticsConfig.HubSpot.AccountObjectCreatedWebhookEnabled {
		router.HandleFunc(analyticsConfig.HubSpot.AccountObjectCreatedWebhookEndpoint, analyticsController.AccountObjectCreated).Methods(http.MethodPost, http.MethodOptions)
	}
	analyticsRouter := router.PathPrefix(analyticsPath).Subrouter()
	analyticsRouter.Use(server.withCSRFProtection)
	analyticsRouter.Use(server.withCORS)
	analyticsRouter.Use(server.withAuth)
	analyticsRouter.HandleFunc("/event", analyticsController.EventTriggered).Methods(http.MethodPost, http.MethodOptions)
	analyticsRouter.HandleFunc("/page", analyticsController.PageEventTriggered).Methods(http.MethodPost, http.MethodOptions)
	analyticsRouter.HandleFunc("/join-placement-waitlist", analyticsController.JoinPlacementWaitlist).Methods(http.MethodPost, http.MethodOptions)
	analyticsRouter.Handle("/send-feedback", server.userIDRateLimiter.Limit(http.HandlerFunc(analyticsController.SendFeedback))).Methods(http.MethodPost, http.MethodOptions)

	oidcEndpoint := oidc.NewEndpoint(
		server.nodeURL, server.config.ExternalAddress,
		logger, oidcService, service,
		server.config.OauthCodeExpiry, server.config.OauthAccessTokenExpiry, server.config.OauthRefreshTokenExpiry,
	)

	router.HandleFunc("/api/v0/.well-known/openid-configuration", oidcEndpoint.WellKnownConfiguration)
	router.Handle("/api/v0/oauth/v2/authorize", server.withAuth(http.HandlerFunc(oidcEndpoint.AuthorizeUser))).Methods(http.MethodPost)
	router.Handle("/api/v0/oauth/v2/tokens", server.ipRateLimiter.Limit(http.HandlerFunc(oidcEndpoint.Tokens))).Methods(http.MethodPost)
	router.Handle("/api/v0/oauth/v2/userinfo", server.ipRateLimiter.Limit(http.HandlerFunc(oidcEndpoint.UserInfo))).Methods(http.MethodGet)
	router.Handle("/api/v0/oauth/v2/clients/{id}", server.withAuth(http.HandlerFunc(oidcEndpoint.GetClient))).Methods(http.MethodGet)

	if ssoEnabled {
		ssoLimit := func(h http.Handler) http.Handler {
			return server.ipRateLimiter.LimitWithRedirect(h, rateLimitedPath)
		}

		ssoRouter := router.PathPrefix("/sso").Subrouter()
		ssoRouter.Handle("/url", server.ipRateLimiter.Limit(http.HandlerFunc(authController.GetSsoUrl)))
		ssoRouter.Handle("/account", server.withAuth(http.HandlerFunc(server.ssoAccountHandler)))
		ssoRouter.Handle("/{provider}", ssoLimit(http.HandlerFunc(authController.BeginSsoFlow)))
		ssoRouter.Handle("/{provider}/callback", ssoLimit(http.HandlerFunc(authController.AuthenticateSso)))
		ssoRouter.Handle("/link/verify", server.ipRateLimiter.Limit(http.HandlerFunc(authController.VerifySsoLink))).Methods(http.MethodPost, http.MethodOptions)
		ssoRouter.Handle("/{provider}/webhook", server.ipRateLimiter.Limit(http.HandlerFunc(authController.HandleSsoWebhook))).Methods(http.MethodPost, http.MethodOptions)
		ssoRouter.Handle("/{provider}/logout", ssoLimit(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				provider := mux.Vars(r)["provider"]
				logoutURL := server.ssoService.GetLogoutURL(r.Context(), provider)
				if logoutURL != "" {
					http.Redirect(w, r, logoutURL, http.StatusFound)
					return
				}
				http.Redirect(w, r, "/sso/"+provider, http.StatusFound)
			},
		)))
		ssoRouter.Handle("/{provider}/post-logout", server.ipRateLimiter.Limit(http.HandlerFunc(authController.SsoPostLogout))).Methods(http.MethodGet, http.MethodOptions)
		ssoRouter.Handle("/{provider}/post-logout-confirm", server.ipRateLimiter.Limit(http.HandlerFunc(authController.SsoPostLogoutConfirm))).Methods(http.MethodGet, http.MethodOptions)
	}

	if server.config.GeneratedAPIEnabled {
		rawUrl := server.config.ExternalAddress + "public/v1"
		target, err := url.Parse(rawUrl)
		if err != nil {
			server.log.Error("unable to parse satellite address", zap.String("url", rawUrl), zap.Error(err))
		} else {
			// this proxy is for backward compatibility with old code that uses the old /api/v0
			// prefix for the generated API. It proxies these requests to the new /public/v1 prefix.
			proxy := &httputil.ReverseProxy{
				Rewrite: func(r *httputil.ProxyRequest) {
					r.Out.URL.Path = strings.TrimPrefix(r.In.URL.Path, "/api/v0")
					r.SetURL(target)
				},
			}
			router.PathPrefix(`/api/v0/{*}`).Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				proxy.ServeHTTP(w, r)
			}))
		}
	}

	router.HandleFunc("/invited", server.handleInvited)
	router.HandleFunc("/activation", server.accountActivationHandler)
	router.HandleFunc("/cancel-password-recovery", server.cancelPasswordRecoveryHandler)

	if server.config.StaticDir != "" {
		if server.config.FrontendEnable {
			fS := http.FileServer(http.Dir(server.config.StaticDir))
			router.PathPrefix("/static/").Handler(server.withCORS(server.brotliMiddleware(http.StripPrefix("/static", fS))))
			router.PathPrefix("/").Handler(server.withCORS(http.HandlerFunc(server.appHandler)))
		} else {
			emailImagesDir := filepath.Join(server.config.StaticDir, "static", "images", "emails")
			fS := http.FileServer(http.Dir(emailImagesDir))
			router.PathPrefix("/static/static/images/emails/").Handler(http.StripPrefix("/static/static/images/emails", fS))
		}
	}

	server.server = http.Server{
		Handler:        server.withRequest(router),
		MaxHeaderBytes: ContentLengthLimit.Int(),
	}

	return &server
}

// Run starts the server that host webapp and api endpoint.
func (server *Server) Run(ctx context.Context) (err error) {
	defer mon.Task()(&ctx)(&err)

	_, err = server.loadErrorTemplate()
	if err != nil {
		return Error.Wrap(err)
	}

	ctx, cancel := context.WithCancel(ctx)
	var group errgroup.Group
	group.Go(func() error {
		<-ctx.Done()
		return server.server.Shutdown(context.Background())
	})
	group.Go(func() error {
		server.ipRateLimiter.Run(ctx)
		return nil
	})
	group.Go(func() error {
		server.userIDRateLimiter.Run(ctx)
		return nil
	})
	group.Go(func() error {
		server.addCardRateLimiter.Run(ctx)
		return nil
	})
	group.Go(func() error {
		server.runGhostSessionCacheCleanup(ctx)
		return nil
	})
	group.Go(func() error {
		defer cancel()
		err := server.server.Serve(server.listener)
		if errs2.IsCanceled(err) || errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		return err
	})

	return group.Wait()
}

// NewFrontendServer creates new instance of console front-end server.
// NB: The return type is currently consoleweb.Server, but it does not contain all the dependencies.
// It should only be used with RunFrontEnd and Close. We plan on moving this to its own type, but
// right now since we have a feature flag to allow the backend server to continue serving the frontend, it
// makes it easier if they are the same type.
func NewFrontendServer(logger *zap.Logger, config Config, listener net.Listener, nodeURL storj.NodeURL, csrfService *csrf.Service, stripePublicKey string) (server *Server, err error) {
	server = &Server{
		log:             logger,
		config:          config,
		listener:        listener,
		nodeURL:         nodeURL,
		stripePublicKey: stripePublicKey,
		csrfService:     csrfService,
	}

	logger.Debug("Starting Satellite UI server.", zap.Stringer("address", server.listener.Addr()))

	router := mux.NewRouter()

	// N.B. This middleware has to be the first one because it has to be called
	// the earliest in the HTTP chain.
	router.Use(newTraceRequestMiddleware(logger, router))
	// by default, set Cache-Control=no-store for all requests
	// if requests should be cached (e.g. static assets), the cache control header can be overridden
	router.Use(cacheNoStoreMiddleware)

	// in local development, proxy certain requests to the console back-end server
	if config.BackendReverseProxy != "" {
		target, err := url.Parse(config.BackendReverseProxy)
		if err != nil {
			return nil, Error.Wrap(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(target)
		logger.Debug("Reverse proxy targeting", zap.String("address", config.BackendReverseProxy))

		router.PathPrefix("/api").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		}))
		router.PathPrefix("/oauth").Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		}))
		router.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		})
		router.HandleFunc("/invited", func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		})
		router.HandleFunc("/activation", func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		})
		router.HandleFunc("/cancel-password-recovery", func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		})
		router.HandleFunc("/registrationToken/", func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		})
		router.HandleFunc("/robots.txt", func(w http.ResponseWriter, r *http.Request) {
			proxy.ServeHTTP(w, r)
		})
	}

	fileServer := http.FileServer(http.Dir(server.config.StaticDir))

	router.HandleFunc("/robots.txt", server.seoHandler)
	router.PathPrefix("/static/").Handler(server.brotliMiddleware(http.StripPrefix("/static", fileServer)))
	router.HandleFunc("/config", server.frontendConfigHandler)
	router.PathPrefix("/").Handler(server.withCORS(http.HandlerFunc(server.appHandler)))

	server.server = http.Server{
		Handler:        server.withRequest(router),
		MaxHeaderBytes: ContentLengthLimit.Int(),
	}
	return server, nil
}

// RunFrontend starts the server that runs the webapp.
func (server *Server) RunFrontend(ctx context.Context) (err error) {
	defer mon.Task()(&ctx)(&err)

	ctx, cancel := context.WithCancel(ctx)
	var group errgroup.Group
	group.Go(func() error {
		<-ctx.Done()
		return server.server.Shutdown(context.Background())
	})
	group.Go(func() error {
		defer cancel()
		err := server.server.Serve(server.listener)
		if errs2.IsCanceled(err) || errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		return err
	})
	return group.Wait()
}

// Close closes server and underlying listener.
func (server *Server) Close() error {
	return server.server.Close()
}

func cacheNoStoreMiddleware(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		handler.ServeHTTP(w, r)
	})
}

// setAppHeaders sets the necessary headers for requests to the app.
func (server *Server) setAppHeaders(w http.ResponseWriter, _ *http.Request) {
	header := w.Header()

	if server.config.CSPEnabled {
		connectSrc := fmt.Sprintf("connect-src 'self' %s %s %s", server.config.ConnectSrcSuffix, server.config.GatewayCredentialsRequestURL, server.config.ComputeGatewayURL)
		scriptSrc := "script-src 'sha256-wAqYV6m2PHGd1WDyFBnZmSoyfCK0jxFAns0vGbdiWUA=' 'nonce-dQw4w9WgXcQ' 'self' *.stripe.com"
		// Those are hashes of charts custom tooltip inline styles. They have to be updated if styles are updated.
		styleSrc := "style-src 'unsafe-hashes' 'sha256-7mY2NKmZ4PuyjGUa4FYC5u36SxXdoUM/zxrlr3BEToo=' 'sha256-PRTMwLUW5ce9tdiUrVCGKqj6wPeuOwGogb1pmyuXhgI=' 'sha256-kwpt3lQZ21rs4cld7/uEm9qI5yAbjYzx+9FGm/XmwNU=' 'sha256-Qf4xqtNKtDLwxce6HLtD5Y6BWpOeR7TnDpNSo+Bhb3s=' 'nonce-dQw4w9WgXcQ' 'self'"
		frameSrc := "frame-src 'self' *.stripe.com " + server.config.PublicLinksharingURL

		appendValues := func(str string, vals ...string) string {
			for _, v := range vals {
				str = fmt.Sprintf("%s %s", str, v)
			}
			return str
		}

		if server.config.Captcha.Login.Hcaptcha.Enabled || server.config.Captcha.Registration.Hcaptcha.Enabled {
			hcap := "https://hcaptcha.com *.hcaptcha.com"
			connectSrc = appendValues(connectSrc, hcap)
			scriptSrc = appendValues(scriptSrc, hcap)
			styleSrc = appendValues(styleSrc, hcap)
			frameSrc = appendValues(frameSrc, hcap)
		}
		if server.config.Captcha.Login.Recaptcha.Enabled || server.config.Captcha.Registration.Recaptcha.Enabled {
			recap := "https://www.google.com/recaptcha/"
			recapSubdomain := "https://recaptcha.google.com/recaptcha/"
			gstatic := "https://www.gstatic.com/recaptcha/"
			scriptSrc = appendValues(scriptSrc, recap, gstatic)
			frameSrc = appendValues(frameSrc, recap, recapSubdomain)
		}
		if server.config.Captcha.Login.Turnstile.Enabled || server.config.Captcha.Registration.Turnstile.Enabled {
			turnstile := "https://challenges.cloudflare.com"
			connectSrc = appendValues(connectSrc, turnstile)
			scriptSrc = appendValues(scriptSrc, turnstile)
			frameSrc = appendValues(frameSrc, turnstile)
		}
		cspValues := []string{
			"default-src 'self'",
			connectSrc,
			scriptSrc,
			styleSrc,
			frameSrc,
			"object-src 'self' " + server.config.ObjectSrcSuffix,
			"frame-ancestors " + server.config.FrameAncestors,
			"img-src 'self' data: blob: " + server.config.ImgSrcSuffix,
			"media-src 'self' blob: " + server.config.MediaSrcSuffix,
		}

		header.Set("Content-Security-Policy", strings.Join(cspValues, "; "))
	}

	header.Set(contentType, "text/html; charset=UTF-8")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Referrer-Policy", "same-origin") // Only expose the referring url when navigating around the satellite itself.
}

// loadBadPasswords loads the bad passwords from a file into a map and encoded string.
func (server *Server) loadBadPasswords() (map[string]struct{}, string, error) {
	if server.config.BadPasswordsFile == "" {
		return nil, "", nil
	}

	bytes, err := os.ReadFile(server.config.BadPasswordsFile)
	if err != nil {
		return nil, "", err
	}

	badPasswords := make(map[string]struct{})
	parsedPasswords := strings.Split(string(bytes), "\n")
	for _, p := range parsedPasswords {
		if p != "" {
			badPasswords[p] = struct{}{}
		}
	}

	return badPasswords, base64.StdEncoding.EncodeToString(bytes), nil
}

// guardAppHandler verifies authentication for the primary provider.
// It returns true if the request is authenticated and should proceed,
// or false if there's a need to authenticate.
func (server *Server) guardAppHandler(w http.ResponseWriter, r *http.Request) bool {
	if !server.ssoEnabled || server.primaryAuthProvider == "" {
		return true
	}
	if r.URL.Path == authErrorPath || r.URL.Path == rateLimitedPath {
		return true
	}

	ctx := r.Context()
	tokenInfo, err := server.cookieAuth.GetToken(r)
	if err != nil {
		if !errors.Is(err, http.ErrNoCookie) {
			server.log.Error("failed to read auth cookie", zap.Error(err))
			http.Redirect(w, r, authErrorPath, http.StatusSeeOther)
			return false
		}

		http.Redirect(w, r, "/sso/"+server.primaryAuthProvider, http.StatusFound)
		return false
	}

	_, _, err = server.service.TokenAuth(ctx, tokenInfo.Token, time.Now())
	if err != nil {
		if console.ErrTokenExpiration.Has(err) {
			http.Redirect(w, r, "/sso/"+server.primaryAuthProvider, http.StatusFound)
			return false
		}
		if !console.ErrUserInactive.Has(err) {
			server.log.Error("token authentication failed", zap.Error(err))
		}
		http.Redirect(w, r, authErrorPath, http.StatusSeeOther)
		return false
	}

	return true
}

// appHandler is web app http handler function.
func (server *Server) appHandler(w http.ResponseWriter, r *http.Request) {
	if !server.guardAppHandler(w, r) {
		return
	}

	if r.URL.Query().Get("fromCompute") != "" {
		if _, err := server.cookieAuth.GetToken(r); err != nil {
			if server.ssoEnabled && server.ssoService != nil {
				// TODO: rework this if we have more than one general SSO provider.
				for _, p := range server.ssoService.GeneralProviders() {
					if server.ssoService.IsProviderConfigured(p) {
						http.Redirect(w, r, "/sso/"+p, http.StatusFound)
						return
					}
				}
			}
		}
	}

	server.setAppHeaders(w, r)

	path := filepath.Join(server.config.StaticDir, "dist", "index.html")
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			server.log.Error("index.html was not generated. run 'npm run build' in the "+server.config.StaticDir+" directory", zap.Error(err))
		} else {
			server.log.Error("error loading index.html", zap.String("path", path), zap.Error(err))
		}
		return
	}

	defer func() {
		if err := file.Close(); err != nil {
			server.log.Error("error closing index.html", zap.String("path", path), zap.Error(err))
		}
	}()

	info, err := file.Stat()
	if err != nil {
		server.log.Error("failed to retrieve index.html file info", zap.Error(err))
		return
	}

	http.ServeContent(w, r, path, info.ModTime(), file)
}

// varBlockerMiddleWare is a middleware that blocks requests from VAR partners.
type varBlockerMiddleWare struct {
	partners map[string]struct{}
	server   *Server
	// routes that should be allowed by the varBlocker regardless
	// of whether the request is from a VAR partner user or not
	allowedRoutes map[string]struct{}
}

// newVarBlockerMiddleWare creates a new instance of varBlocker.
func newVarBlockerMiddleWare(server *Server, varPartners []string, allowedRoutes []string) *varBlockerMiddleWare {
	partners := make(map[string]struct{}, len(varPartners))
	for _, partner := range varPartners {
		partners[partner] = struct{}{}
	}
	allowed := make(map[string]struct{}, len(allowedRoutes))
	for _, route := range allowedRoutes {
		allowed[route] = struct{}{}
	}
	return &varBlockerMiddleWare{
		partners:      partners,
		server:        server,
		allowedRoutes: allowed,
	}
}

// withVarBlocker blocks requests from VAR partners.
func (v *varBlockerMiddleWare) withVarBlocker(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		ctx := r.Context()

		defer mon.Task()(&ctx)(&err)

		if _, ok := v.allowedRoutes[r.URL.Path]; !ok {
			user, err := console.GetUser(ctx)
			if err != nil {
				web.ServeJSONError(ctx, v.server.log, w, http.StatusForbidden, Error.Wrap(err))
				return
			}
			if _, ok := v.partners[string(user.UserAgent)]; ok {
				web.ServeJSONError(ctx, v.server.log, w, http.StatusForbidden, errs.New("VAR Partner not supported"))
				return
			}
		}

		handler.ServeHTTP(w, r.Clone(ctx))
	})
}

// withCORS handles setting CORS-related headers on an http request.
func (server *Server) withCORS(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", strings.Trim(server.config.ExternalAddress, "/"))
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Allow-Headers", "Accept, Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization")
		w.Header().Set("Access-Control-Expose-Headers", "*, Authorization")

		if r.Method == http.MethodOptions {
			match := &mux.RouteMatch{}
			if server.router.Match(r, match) {
				methods, err := match.Route.GetMethods()
				if err == nil && len(methods) > 0 {
					w.Header().Set("Access-Control-Allow-Methods", strings.Join(methods, ", "))
				}
			}
			return
		}

		handler.ServeHTTP(w, r)
	})
}

// withAuth performs initial authorization before every request.
func (server *Server) withAuth(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		ctx := r.Context()

		defer mon.Task()(&ctx)(&err)

		defer func() {
			if err != nil {
				web.ServeJSONError(ctx, server.log, w, http.StatusUnauthorized, console.ErrUnauthorized.Wrap(err))
				server.cookieAuth.RemoveTokenCookie(w)
			}
		}()

		tokenInfo, err := server.cookieAuth.GetToken(r)
		if err != nil {
			return
		}

		newCtx, session, err := server.service.TokenAuth(ctx, tokenInfo.Token, time.Now())
		if err != nil {
			return
		}
		ctx = newCtx

		if server.config.GhostSessionCheckEnabled {
			if gsErr := server.checkGhostSession(ctx, r, session); gsErr != nil {
				server.log.Error("failed to check ghost session", zap.Error(gsErr))
			}
		}

		handler.ServeHTTP(w, r.Clone(ctx))
	})
}

func (server *Server) checkGhostSession(ctx context.Context, r *http.Request, session *consoleauth.WebappSession) error {
	if session == nil {
		return nil
	}

	ip, err := web.GetRequestIP(r)
	if err != nil {
		return err
	}
	userAgent := r.UserAgent()

	if session.UserAgent != userAgent || session.Address != ip {
		user, err := console.GetUser(ctx)
		if err != nil {
			return err
		}

		// Atomic check-and-send operation to prevent race conditions.
		server.ghostSessionEmailMutex.Lock()
		defer server.ghostSessionEmailMutex.Unlock()

		lastSent, exists := server.ghostSessionEmailSent[user.ID]
		if exists && time.Since(lastSent) < 2*time.Hour {
			return nil // Email sent recently, skip.
		}

		// Simple size limit: if we're at capacity, remove a random entry.
		if len(server.ghostSessionEmailSent) >= server.config.GhostSessionCacheLimit {
			for cached := range server.ghostSessionEmailSent {
				if cached != user.ID {
					delete(server.ghostSessionEmailSent, cached)
					break
				}
			}
		}

		server.ghostSessionEmailSent[user.ID] = time.Now()
		server.hubspotMailService.SendAsync(ctx, &hubspotmails.SendEmailRequest{
			Kind: hubspotmails.GhostSessionWarning,
			To:   user.Email,
		})
	}

	return nil
}

// runGhostSessionCacheCleanup periodically cleans up old ghost session email timestamps to prevent memory leaks.
func (server *Server) runGhostSessionCacheCleanup(ctx context.Context) {
	ticker := time.NewTicker(24 * time.Hour) // Clean up daily.
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// Remove timestamps older than 24 hours.
			cutoff := time.Now().Add(-24 * time.Hour)
			server.ghostSessionEmailMutex.Lock()

			var removed int
			for userID, timestamp := range server.ghostSessionEmailSent {
				if timestamp.Before(cutoff) {
					delete(server.ghostSessionEmailSent, userID)
					removed++
				}
			}

			server.ghostSessionEmailMutex.Unlock()

			server.log.Info("Cleaned up old ghost session email timestamps", zap.Int("removed", removed))
		}
	}
}

// withRequest ensures the http request itself is reachable from the context.
func (server *Server) withRequest(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r.Clone(console.WithRequest(r.Context(), r)))
	})
}

// withCSRFProtection validates the CSRF token using double-submit cookie pattern.
func (server *Server) withCSRFProtection(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !server.config.CSRFProtectionEnabled {
			handler.ServeHTTP(w, r)
			return
		}

		var err error
		ctx := r.Context()

		defer mon.Task()(&ctx)(&err)

		csrfCookie, err := r.Cookie(csrf.CookieName)
		if err != nil {
			web.ServeJSONError(ctx, server.log, w, http.StatusForbidden, errs.New("CSRF token cookie missing"))
			return
		}

		csrfHeaderToken := r.Header.Get("X-CSRF-Token")

		if csrfHeaderToken != csrfCookie.Value {
			web.ServeJSONError(ctx, server.log, w, http.StatusForbidden, errs.New("Invalid CSRF token"))
			return
		}

		if csrfHeaderToken != "" {
			err = server.service.ValidateSecurityToken(csrfHeaderToken)
			if err != nil {
				web.ServeJSONError(ctx, server.log, w, http.StatusForbidden, err)
				return
			}
		}

		handler.ServeHTTP(w, r)
	})
}

// frontendConfigHandler handles sending the frontend config to the client.
func (server *Server) frontendConfigHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defer mon.Task()(&ctx)(nil)

	csrfToken := ""
	if server.config.CSRFProtectionEnabled {
		existing := server.csrfService.GetCookie(r)
		if existing != "" {
			// If the CSRF cookie already exists, use it.
			// This is to prevent setting a new CSRF token on every request and resolve multi-tab issue.
			csrfToken = existing
		} else {
			token, err := server.csrfService.SetCookie(w)
			if err != nil {
				server.log.Error("Failed to set CSRF cookie", zap.Error(err))
			} else {
				csrfToken = token
			}
		}
	}

	minimumChargeDate, err := server.minimumChargeConfig.GetEffectiveDate()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		server.log.Error("failed to get minimum charge date", zap.Error(err))
		return
	}

	minimumChargeCleanupDate, err := server.minimumChargeConfig.GetCleanupDate()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		server.log.Error("failed to get minimum charge cleanup date", zap.Error(err))
		return
	}

	var previousPricingUpdateDate *time.Time
	if server.config.PreviousPricingUpdateDate != "" {
		date, err := time.Parse("2006-01-02", server.config.PreviousPricingUpdateDate)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			server.log.Error("failed to get new pricing date", zap.Error(err))
			return
		}

		previousPricingUpdateDate = &date
	}

	var generalSsoProviders []string
	generalSsoEnabled := false
	if server.ssoEnabled && server.ssoService != nil {
		for _, p := range server.ssoService.GeneralProviders() {
			if server.ssoService.IsProviderConfigured(p) {
				generalSsoProviders = append(generalSsoProviders, p)
			}
		}
		if len(generalSsoProviders) > 0 {
			generalSsoEnabled = true
		}
	}

	primaryAuthLoginURL := ""
	primaryAuthLogoutURL := ""
	if server.ssoEnabled && server.ssoService.PrimaryAuthProvider() != "" {
		primaryAuthLoginURL = "/sso/" + server.primaryAuthProvider
		primaryAuthLogoutURL = "/sso/" + server.primaryAuthProvider + "/logout"
	}

	cfg := FrontendConfig{
		ExternalAddress:                        server.getExternalAddress(),
		SatelliteName:                          server.config.SatelliteName,
		SatelliteNodeURL:                       server.nodeURL.String(),
		StripePublicKey:                        server.stripePublicKey,
		PartneredSatellites:                    server.config.PartneredSatellites,
		DefaultProjectLimit:                    server.config.DefaultProjectLimit,
		GeneralRequestURL:                      server.config.GeneralRequestURL,
		ProjectLimitsIncreaseRequestURL:        server.config.ProjectLimitsIncreaseRequestURL,
		GatewayCredentialsRequestURL:           server.config.GatewayCredentialsRequestURL,
		IsBetaSatellite:                        server.config.IsBetaSatellite,
		DocumentationURL:                       server.config.DocumentationURL,
		CouponCodeBillingUIEnabled:             server.config.CouponCodeBillingUIEnabled,
		LinksharingURL:                         server.config.LinksharingURL,
		PublicLinksharingURL:                   server.config.PublicLinksharingURL,
		DefaultPaidStorageLimit:                server.config.UsageLimits.Storage.Paid,
		DefaultPaidBandwidthLimit:              server.config.UsageLimits.Bandwidth.Paid,
		Captcha:                                server.config.Captcha,
		InactivityTimerEnabled:                 server.config.Session.InactivityTimerEnabled,
		InactivityTimerDuration:                server.config.Session.InactivityTimerDuration,
		InactivityTimerViewerEnabled:           server.config.Session.InactivityTimerViewerEnabled,
		OptionalSignupSuccessURL:               server.config.OptionalSignupSuccessURL,
		HomepageURL:                            server.config.HomepageURL,
		DepositToken:                           server.config.DepositToken,
		PasswordMinimumLength:                  console.PasswordMinimumLength,
		PasswordMaximumLength:                  console.PasswordMaximumLength,
		ABTestingEnabled:                       server.config.ABTesting.Enabled,
		PricingPackagesEnabled:                 server.config.PricingPackagesEnabled,
		NeededTransactionConfirmations:         server.neededTokenPaymentConfirmations,
		DepositBonusRate:                       server.depositBonusRate,
		BillingFeaturesEnabled:                 server.config.BillingFeaturesEnabled,
		UnregisteredInviteEmailsEnabled:        server.config.UnregisteredInviteEmailsEnabled,
		LimitIncreaseRequestEnabled:            server.config.LimitIncreaseRequestEnabled,
		SignupActivationCodeEnabled:            server.config.SignupActivationCodeEnabled,
		AllowedUsageReportDateRange:            server.config.AllowedUsageReportDateRange,
		EnableRegionTag:                        server.config.EnableRegionTag,
		EmissionImpactViewEnabled:              server.config.EmissionImpactViewEnabled,
		SegmentsUIEnabled:                      server.config.SegmentsUIEnabled,
		AnalyticsEnabled:                       server.AnalyticsConfig.Enabled,
		DaysBeforeTrialEndNotification:         server.config.DaysBeforeTrialEndNotification,
		ObjectBrowserKeyNamePrefix:             server.config.ObjectBrowserKeyNamePrefix,
		ObjectBrowserKeyLifetime:               server.config.ObjectBrowserKeyLifetime,
		MaxNameCharacters:                      server.config.MaxNameCharacters,
		BillingInformationTabEnabled:           server.config.BillingInformationTabEnabled,
		SatelliteManagedEncryptionEnabled:      server.config.SatelliteManagedEncryptionEnabled,
		ManagedEncryptionPathEncryptionEnabled: server.config.ManagedEncryption.PathEncryptionEnabled,
		AccessCreationViaAPIEnabled:            server.config.AccessCreationViaAPIEnabled && server.config.AccessCreationHttpApiEnabled && server.config.UseGeneratedPrivateAPI,
		BucketCreationViaAPIEnabled:            server.config.BucketCreationViaAPIEnabled && server.config.BucketCreationHttpApiEnabled && server.config.UseGeneratedPrivateAPI,
		HideProjectEncryptionOptions:           server.config.HideProjectEncryptionOptions && server.config.SatelliteManagedEncryptionEnabled,
		EmailChangeFlowEnabled:                 server.config.EmailChangeFlowEnabled,
		SelfServeAccountDeleteEnabled:          server.config.SelfServeAccountDeleteEnabled,
		DeleteProjectEnabled:                   server.config.DeleteProjectEnabled,
		NoLimitsUiEnabled:                      server.config.NoLimitsUiEnabled,
		DomainsPageEnabled:                     server.config.DomainsPageEnabled,
		ActiveSessionsViewEnabled:              server.config.ActiveSessionsViewEnabled,
		VersioningUIEnabled:                    server.config.BucketVersioningUIEnabled,
		ObjectLockUIEnabled:                    server.config.ObjectLockUIEnabled,
		ValdiSignUpURL:                         server.config.ValdiSignUpURL,
		SsoEnabled:                             server.ssoEnabled,
		GeneralSsoEnabled:                      generalSsoEnabled,
		GeneralSsoProviders:                    generalSsoProviders,
		PrimaryAuthLoginURL:                    primaryAuthLoginURL,
		PrimaryAuthLogoutURL:                   primaryAuthLogoutURL,
		SelfServePlacementSelectEnabled:        server.config.Placement.SelfServeEnabled,
		CSRFToken:                              csrfToken,
		BillingStripeCheckoutEnabled:           server.config.BillingStripeCheckoutEnabled,
		MaxAddFundsAmount:                      server.config.MaxAddFundsAmount,
		MinAddFundsAmount:                      server.config.MinAddFundsAmount,
		DownloadPrefixEnabled:                  server.config.DownloadPrefixEnabled,
		ZipDownloadLimit:                       server.config.ZipDownloadLimit,
		LiveCheckBadPasswords:                  server.config.LiveCheckBadPasswords,
		RestAPIKeysUIEnabled:                   server.config.RestAPIKeysUIEnabled && server.config.UseNewRestKeysTable,
		RestAPIKeysDocLink:                     server.config.RestAPIKeysDocLink,
		ZkSyncContractAddress:                  server.config.ZkSyncContractAddress,
		NewDetailedUsageReportEnabled:          server.config.NewDetailedUsageReportEnabled,
		UpgradePayUpfrontAmount:                server.config.UpgradePayUpfrontAmount,
		LegacyUpgradePayUpfrontAmount:          server.config.LegacyUpgradePayUpfrontAmount,
		LegacyPricingUserAgents:                server.legacyPricingUserAgents,
		UserFeedbackEnabled:                    server.config.UserFeedbackEnabled,
		UseGeneratedPrivateAPI:                 server.config.UseGeneratedPrivateAPI,
		Announcement:                           server.config.Announcement,
		ComputeUIEnabled:                       server.config.ComputeUiEnabled && server.entitlementsEnabled,
		EntitlementsEnabled:                    server.entitlementsEnabled,
		ShowNewPricingTiers:                    server.config.ShowNewPricingTiers,
		ComputeGatewayURL:                      server.config.ComputeGatewayURL,
		PreviousPricingUpdateDate:              previousPricingUpdateDate,
		ProductPriceSummaries:                  server.productPriceSummaries,
		ScheduleMeetingURL:                     server.config.ScheduleMeetingURL,
		ObjectMountTermsURL:                    server.config.ObjectMountTermsURL,
		HideUplinkBehavior:                     server.config.HideUplinkBehavior,
		BucketLimitsUIEnabled:                  server.config.BucketLimitsUIEnabled,
		AuthMigrationModeEnabled:               server.config.AuthMigrationModeEnabled,
		ExternalComputeURL:                     server.config.ExternalComputeURL,
		OpenRegistrationEnabled:                server.config.OpenRegistrationEnabled,
		ProjectLimitNotificationsEnabled:       server.config.ProjectLimitNotificationsEnabled,
		BucketEventingUIEnabled:                server.config.BucketEventingUIEnabled,
		ProjectInvitationsEnabled:              server.config.ProjectInvitationsEnabled,
		AccountInfoEnabledFields:               server.config.AccountInfoEnabledFields,
		FreeTrialDuration:                      server.config.FreeTrialDuration,
		OptInPopupEnabled:                      server.config.OptInPopupEnabled,
		NewProjectTierLockEnabled:              server.config.Placement.NewProjectTierLockEnabled,
		AllowedPlacementsForNewProjects: server.newProjectPlacements(
			server.config.Placement.AllowedPlacementIdsForNewProjects,
			server.config.Placement.SelfServeDetails,
			func(id storj.PlacementConstraint) payments.ProjectUsagePriceModel {
				return server.service.GetDefaultPlacementPriceModel(ctx, id)
			},
		),
		LegacyAllowedPlacementsForNewProjects: server.newProjectPlacements(
			server.config.Placement.LegacyAllowedPlacementIdsForNewProjects,
			server.config.Placement.LegacySelfServeDetails,
			func(id storj.PlacementConstraint) payments.ProjectUsagePriceModel {
				return server.service.GetLegacyDefaultPlacementPriceModel(ctx, id)
			},
		),
		MinimumCharge: console.MinimumChargeConfig{
			Enabled:      server.minimumChargeConfig.Amount > 0 || server.minimumChargeConfig.LegacyAmount > 0,
			Amount:       server.minimumChargeConfig.Amount,
			LegacyAmount: server.minimumChargeConfig.LegacyAmount,
			StartDate:    minimumChargeDate,
			CleanupDate:  minimumChargeCleanupDate,
		},
		StorageMBMonthCents:         server.usagePrices.StorageMBMonthCents.String(),
		EgressMBCents:               server.usagePrices.EgressMBCents.String(),
		SegmentMonthCents:           server.usagePrices.SegmentMonthCents.String(),
		OptOutFreezeDate:            server.config.AccountFreeze.OptOutFreezeDate,
		OptOutFreezeOptedOutOnly:    server.optOutFreezeOptedOutOnly,
		OptOutFreezeGracePeriodDays: int(server.config.AccountFreeze.OptOutFreezeGracePeriod.Hours() / 24),
		NewPricingEffectiveDate:     server.config.NewPricingEffectiveDate,
	}

	if server.config.SingleWhiteLabel.Enabled() {
		applySingleWhiteLabel(&cfg, server.config.SingleWhiteLabel)
	}

	w.Header().Set(contentType, applicationJSON)

	err = json.NewEncoder(w).Encode(&cfg)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		server.log.Error("failed to write frontend config", zap.Error(err))
	}
}

// applySingleWhiteLabel replaces the values of the frontend config which point
// to the default Storj brand, with the white label ones, or removes them when
// the white label has no equivalent. The global values default to Storj URLs
// and white-labeled consoles must not expose them, even in API responses.
func applySingleWhiteLabel(cfg *FrontendConfig, wl console.SingleWhiteLabelConfig) {
	cfg.HomepageURL = wl.HomepageURL
	cfg.DocumentationURL = wl.DocsURL
	cfg.GeneralRequestURL = wl.SupportURL
	cfg.ProjectLimitsIncreaseRequestURL = wl.SupportURL
	cfg.ScheduleMeetingURL = wl.GetInTouchURL

	// White-labeled consoles don't offer switching to other Storj satellites.
	cfg.PartneredSatellites = nil
	// Signups must stay on the white-labeled console instead of being
	// redirected to a Storj conversion tracking page.
	cfg.OptionalSignupSuccessURL = ""
	if !cfg.ComputeUIEnabled {
		cfg.ComputeGatewayURL = ""
	}
}

// ssoAccountHandler redirects authenticated users to the external auth provider's
// self-service account management page.
func (server *Server) ssoAccountHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defer mon.Task()(&ctx)(nil)

	accountURL := server.ssoService.GetAccountURL()
	if accountURL == "" {
		http.Error(w, "account URL not configured", http.StatusNotFound)
		return
	}

	user, err := console.GetUser(ctx)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	redirectURL, err := url.Parse(accountURL)
	if err != nil {
		http.Error(w, "invalid account URL", http.StatusInternalServerError)
		return
	}

	q := redirectURL.Query()
	q.Set("login_hint", user.Email)
	redirectURL.RawQuery = q.Encode()

	http.Redirect(w, r, redirectURL.String(), http.StatusFound)
}

// getBranding returns branding configuration.
func (server *Server) getBranding(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defer mon.Task()(&ctx)(nil)

	branding := server.resolveBranding()

	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Header().Set(contentType, applicationJSON)

	if err := json.NewEncoder(w).Encode(&branding); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		server.log.Error("failed to write branding config", zap.Error(err))
	}
}

// brandingFromWhiteLabelConfig converts a WhiteLabelConfig to BrandingConfig.
func brandingFromWhiteLabelConfig(wlConfig console.WhiteLabelConfig, defaultHomepageURL, defaultTermsURL string) BrandingConfig {
	privacyPolicyURL := wlConfig.PrivacyPolicyURL
	if privacyPolicyURL == "" {
		privacyPolicyURL = defaultHomepageURL + "/privacy-policy/"
	}
	termsOfServiceURL := wlConfig.TermsOfServiceURL
	if termsOfServiceURL == "" {
		termsOfServiceURL = defaultTermsURL
	}

	return BrandingConfig{
		Name:              wlConfig.Name,
		LogoURLs:          wlConfig.LogoURLs,
		FaviconURLs:       wlConfig.FaviconURLs,
		Colors:            wlConfig.Colors,
		SupportURL:        wlConfig.SupportURL,
		DocsURL:           wlConfig.DocsURL,
		HomepageURL:       wlConfig.HomepageURL,
		GetInTouchURL:     wlConfig.GetInTouchURL,
		GatewayURL:        wlConfig.GatewayURL,
		PrivacyPolicyURL:  privacyPolicyURL,
		TermsOfServiceURL: termsOfServiceURL,
		FreeTrialsEnabled: wlConfig.FreeTrialsEnabled,
	}
}

// resolveBranding returns the branding configuration based on tenant context.
func (server *Server) resolveBranding() BrandingConfig {
	// Default Storj branding.
	branding := BrandingConfig{
		Name: "Storj",
		LogoURLs: map[string]string{
			"full-light":  "/static/static/images/logo.svg",
			"full-dark":   "/static/static/images/logo-dark.svg",
			"small-light": "/static/static/images/logo-small.svg",
			"small-dark":  "/static/static/images/logo-small.svg",
		},
		FaviconURLs: map[string]string{
			"16x16":       "/static/static/images/favicons/favicon-16x16.png",
			"32x32":       "/static/static/images/favicons/favicon-32x32.png",
			"apple-touch": "/static/static/images/favicons/apple-touch-icon.png",
		},
		Colors: map[string]string{
			"primary-light":      "#0052FF",
			"primary-dark":       "#0052FF",
			"on-primary-light":   "#FFFFFF",
			"on-primary-dark":    "#FFFFFF",
			"secondary-light":    "#091C45",
			"secondary-dark":     "#537CFF",
			"on-secondary-light": "#FFFFFF",
			"on-secondary-dark":  "#FFFFFF",
			"background-light":   "#FCFCFD",
			"background-dark":    "#000A20",
			"surface-light":      "#FFFFFF",
			"surface-dark":       "#000B21",
			"on-surface-light":   "#000000",
			"on-surface-dark":    "#FFFFFF",
			"success-light":      "#00B661",
			"success-dark":       "#00E366",
			"info-light":         "#0059D0",
			"info-dark":          "#2196f3",
			"warning-light":      "#FF7F00",
			"warning-dark":       "#FF8A00",
		},
		SupportURL:        server.config.GeneralRequestURL,
		DocsURL:           server.config.DocumentationURL,
		HomepageURL:       server.config.HomepageURL,
		GetInTouchURL:     server.config.ScheduleMeetingURL,
		PrivacyPolicyURL:  server.config.HomepageURL + "/privacy-policy/",
		TermsOfServiceURL: server.config.TermsAndConditionsURL,
		FreeTrialsEnabled: true,
	}

	// Use single white label branding if enabled.
	if server.config.SingleWhiteLabel.Enabled() {
		wlConfig := server.config.SingleWhiteLabel.ToWhiteLabelConfig()
		branding = brandingFromWhiteLabelConfig(wlConfig, server.config.HomepageURL, server.config.TermsAndConditionsURL)
	}

	return branding
}

func (server *Server) partnerUIConfigHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defer mon.Task()(&ctx)(nil)

	var partner string
	var ok bool
	if partner, ok = mux.Vars(r)["partner"]; !ok {
		w.WriteHeader(http.StatusBadRequest)
		server.log.Error("missing partner in request URL")
		return
	}

	var kind string
	if kind, ok = mux.Vars(r)["kind"]; !ok {
		w.WriteHeader(http.StatusBadRequest)
		server.log.Error("missing config kind in request URL")
		return
	}

	var partnerCfg console.UIConfig
	if partnerCfg, ok = server.config.PartnerUI.Value[partner]; !ok {
		w.WriteHeader(http.StatusNotFound)
		server.log.Error("missing config for partner in request URL", zap.String("partner", partner))
		return
	}
	var cfg map[string]any
	switch kind {
	case "signup":
		cfg = partnerCfg.Signup
	case "onboarding":
		cfg = partnerCfg.Onboarding
	case "pricing-plan":
		cfg = partnerCfg.PricingPlan
	case "billing":
		cfg = partnerCfg.Billing
	case "upgrade":
		cfg = partnerCfg.Upgrade
	default:
		w.WriteHeader(http.StatusBadRequest)
		server.log.Error("invalid config kind in request URL", zap.String("kind", kind))
		return
	}

	w.Header().Set(contentType, applicationJSON)

	err := json.NewEncoder(w).Encode(&cfg)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		server.log.Error("failed to write partner UI config", zap.Error(err))
	}
}

// createRegistrationTokenHandler is web app http handler function.
func (server *Server) createRegistrationTokenHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defer mon.Task()(&ctx)(nil)
	w.Header().Set(contentType, applicationJSON)

	var response struct {
		Secret string `json:"secret"`
		Error  string `json:"error,omitempty"`
	}

	defer func() {
		err := json.NewEncoder(w).Encode(&response)
		if err != nil {
			server.log.Error(err.Error())
		}
	}()

	// An empty auth token disables the endpoint. Otherwise an empty Authorization
	// header would match it.
	equality := subtle.ConstantTimeCompare(
		[]byte(r.Header.Get("Authorization")),
		[]byte(server.config.AuthToken),
	)
	if server.config.AuthToken == "" || equality != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		response.Error = "unauthorized"
		return
	}

	projectsLimitInput := r.URL.Query().Get("projectsLimit")

	projectsLimit, err := strconv.Atoi(projectsLimitInput)
	if err != nil {
		response.Error = err.Error()
		return
	}

	token, err := server.service.CreateRegToken(ctx, projectsLimit)
	if err != nil {
		response.Error = err.Error()
		return
	}

	response.Secret = token.Secret.String()
}

// accountActivationHandler is web app http handler function.
func (server *Server) accountActivationHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defer mon.Task()(&ctx)(nil)
	activationToken := r.URL.Query().Get("token")

	externalAddr := server.getExternalAddress()

	user, err := server.service.ActivateAccount(ctx, activationToken)
	if err != nil {
		if console.ErrTokenInvalid.Has(err) {
			server.log.Debug("account activation",
				zap.String("token", activationToken),
				zap.Error(err),
			)
			server.serveError(w, http.StatusBadRequest)
			return
		}

		if console.ErrTokenExpiration.Has(err) {
			server.log.Debug("account activation",
				zap.String("token", activationToken),
				zap.Error(err),
			)
			http.Redirect(w, r, externalAddr+"activate?expired=true", http.StatusTemporaryRedirect)
			return
		}

		if console.ErrEmailUsed.Has(err) {
			server.log.Debug("account activation",
				zap.String("token", activationToken),
				zap.Error(err),
			)
			http.Redirect(w, r, externalAddr+"login?activated=false", http.StatusTemporaryRedirect)
			return
		}

		if console.Error.Has(err) {
			server.log.Error("activation: failed to activate account with a valid token",
				zap.Error(err))
			server.serveError(w, http.StatusInternalServerError)
			return
		}

		server.log.Error(
			"activation: failed to activate account with a valid token and unknown error type. BUG: missed error type check",
			zap.Error(err))
		server.serveError(w, http.StatusInternalServerError)
		return
	}

	ip, err := web.GetRequestIP(r)
	if err != nil {
		server.serveError(w, http.StatusInternalServerError)
		return
	}

	tokenInfo, err := server.service.GenerateSessionToken(ctx, console.SessionTokenRequest{
		UserID:          user.ID,
		TenantID:        user.TenantID,
		Email:           user.Email,
		IP:              ip,
		UserAgent:       r.UserAgent(),
		AnonymousID:     consoleapi.LoadAjsAnonymousID(r),
		CustomDuration:  nil,
		HubspotObjectID: user.HubspotObjectID,
	})
	if err != nil {
		server.serveError(w, http.StatusInternalServerError)
		return
	}

	server.cookieAuth.SetTokenCookie(w, *tokenInfo)

	http.Redirect(w, r, externalAddr, http.StatusTemporaryRedirect)
}

func (server *Server) cancelPasswordRecoveryHandler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defer mon.Task()(&ctx)(nil)
	recoveryToken := r.URL.Query().Get("token")

	// No need to check error as we anyway redirect user to support page
	_ = server.service.RevokeResetPasswordToken(ctx, recoveryToken)

	// White-labeled consoles must send their users to the tenant's support page.
	if server.config.SingleWhiteLabel.Enabled() && server.config.SingleWhiteLabel.SupportURL != "" {
		http.Redirect(w, r, server.config.SingleWhiteLabel.SupportURL, http.StatusSeeOther)
		return
	}

	// TODO: Should place this link to config
	http.Redirect(w, r, "https://storjlabs.atlassian.net/servicedesk/customer/portals", http.StatusSeeOther)
}

// getExternalAddress returns the external address.
// If single white label mode is enabled with an external address, it returns that;
// otherwise, it falls back to the global external address.
// The returned address always has a trailing slash.
func (server *Server) getExternalAddress() string {
	if server.config.SingleWhiteLabel.Enabled() && server.config.SingleWhiteLabel.ExternalAddress != "" {
		addr := server.config.SingleWhiteLabel.ExternalAddress
		if !strings.HasSuffix(addr, "/") {
			addr += "/"
		}
		return addr
	}
	return server.config.ExternalAddress
}

func (server *Server) handleInvited(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	defer mon.Task()(&ctx)(nil)

	token := r.URL.Query().Get("invite")
	if token == "" {
		server.serveError(w, http.StatusBadRequest)
		return
	}

	externalAddr := server.getExternalAddress()
	loginLink := externalAddr + "login"
	projectsLink := externalAddr + "projects"

	// Check if the user is already logged in.
	isLoggedIn := false
	if tokenInfo, err := server.cookieAuth.GetToken(r); err == nil {
		if _, _, err := server.service.TokenAuth(ctx, tokenInfo.Token, time.Now()); err == nil {
			isLoggedIn = true
		}
	}

	invite, err := server.service.GetInviteByToken(ctx, token)
	if err != nil {
		server.log.Error("handleInvited: error checking invitation", zap.Error(err))

		if console.ErrProjectInviteInvalid.Has(err) {
			if isLoggedIn {
				http.Redirect(w, r, projectsLink+"?invite_invalid=true", http.StatusTemporaryRedirect)
				return
			}
			http.Redirect(w, r, loginLink+"?invite_invalid=true", http.StatusTemporaryRedirect)
			return
		}
		server.serveError(w, http.StatusInternalServerError)
		return
	}

	if isLoggedIn {
		// Logged-in user: redirect directly to projects page where the pending invite will be visible.
		http.Redirect(w, r, projectsLink, http.StatusTemporaryRedirect)
		return
	}

	user, _, err := server.service.GetUserByEmailWithUnverified(ctx, invite.Email)
	if err != nil && !console.ErrEmailNotFound.Has(err) {
		server.log.Error("error getting invitation recipient", zap.Error(err))
		server.serveError(w, http.StatusInternalServerError)
		return
	}
	if user != nil {
		http.Redirect(w, r, loginLink+"?email="+url.QueryEscape(user.Email), http.StatusTemporaryRedirect)
		return
	}

	params := url.Values{"email": {strings.ToLower(invite.Email)}}

	if invite.InviterID != nil {
		inviter, err := server.service.GetUser(ctx, *invite.InviterID)
		if err != nil {
			server.log.Error("error getting invitation sender", zap.Error(err))
			server.serveError(w, http.StatusInternalServerError)
			return
		}
		params.Add("inviter_email", inviter.Email)

		server.analytics.TrackInviteLinkClicked(inviter.Email, invite.Email)
	}

	http.Redirect(w, r, externalAddr+"signup?"+params.Encode(), http.StatusTemporaryRedirect)
}

// errorPageData holds data for the error page template.
type errorPageData struct {
	StatusCode   int
	BrandName    string
	LogoURL      string
	HomepageURL  string
	PrimaryColor string
}

// serveError serves a static error page with whitelabel branding.
func (server *Server) serveError(w http.ResponseWriter, status int) {
	w.WriteHeader(status)

	tmpl, err := server.loadErrorTemplate()
	if err != nil {
		server.log.Error("unable to load error template", zap.Error(err))
		return
	}

	branding := server.resolveBranding()

	logoURL := branding.LogoURLs["full-light"]
	if logoURL == "" {
		logoURL = "/static/static/errors/logo.svg"
	}

	primaryColor := branding.Colors["primary-light"]
	if primaryColor == "" {
		primaryColor = "#0052FF"
	}

	homepageURL := branding.HomepageURL
	if homepageURL == "" {
		homepageURL = "/"
	}

	data := errorPageData{
		StatusCode:   status,
		BrandName:    branding.Name,
		LogoURL:      logoURL,
		HomepageURL:  homepageURL,
		PrimaryColor: primaryColor,
	}

	err = tmpl.Execute(w, data)
	if err != nil {
		server.log.Error("cannot parse error template", zap.Error(err))
	}
}

// seoHandler used to communicate with web crawlers and other web robots.
func (server *Server) seoHandler(w http.ResponseWriter, _ *http.Request) {
	header := w.Header()

	header.Set(contentType, typeByExtension(".txt"))
	header.Set("X-Content-Type-Options", "nosniff")

	_, err := w.Write([]byte(server.config.SEO))
	if err != nil {
		server.log.Error(err.Error())
	}
}

// brotliMiddleware is used to compress static content using brotli to minify resources if browser support such decoding.
func (server *Server) brotliMiddleware(fn http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=31536000")
		w.Header().Set("X-Content-Type-Options", "nosniff")

		isBrotliSupported := strings.Contains(r.Header.Get("Accept-Encoding"), "br")
		if !isBrotliSupported {
			fn.ServeHTTP(w, r)
			return
		}

		info, err := os.Stat(server.config.StaticDir + strings.TrimPrefix(r.URL.Path, "/static") + ".br")
		if err != nil {
			fn.ServeHTTP(w, r)
			return
		}

		extension := filepath.Ext(info.Name()[:len(info.Name())-3])
		w.Header().Set(contentType, typeByExtension(extension))
		w.Header().Set("Content-Encoding", "br")

		newRequest := new(http.Request)
		*newRequest = *r
		newRequest.URL = new(url.URL)
		*newRequest.URL = *r.URL
		newRequest.URL.Path += ".br"

		fn.ServeHTTP(w, newRequest)
	})
}

//go:embed error_fallback.html
var errorTemplateFallback string

// loadTemplates is used to initialize the error page template.
func (server *Server) loadErrorTemplate() (_ *template.Template, err error) {
	if server.errorTemplate == nil || server.config.Watch {
		server.errorTemplate, err = template.ParseFiles(filepath.Join(server.config.StaticDir, "static", "errors", "error.html"))
		if err != nil {
			server.log.Error("failed to load error.html template, falling back to error_fallback.html", zap.Error(err))
			server.errorTemplate, err = template.New("").Parse(errorTemplateFallback)
			if err != nil {
				return nil, Error.Wrap(err)
			}
		}
	}

	return server.errorTemplate, nil
}

// TestSetAuthToken sets the auth token of the registration token endpoint.
// This is intended for use in tests only.
func (server *Server) TestSetAuthToken(token string) {
	server.config.AuthToken = token
}

// TestSetTenantHostnameMap sets the hostname-to-tenantID mapping used by the tenancy middleware.
// This is intended for use in tests only.
func (server *Server) TestSetTenantHostnameMap(m map[string]string) {
	for k, v := range m {
		server.tenantHostnameMap[k] = v
	}
}

func (server *Server) newProjectPlacements(
	ids console.AllowedPlacementIDsForNewProjects,
	details console.PlacementDetails,
	priceModel func(storj.PlacementConstraint) payments.ProjectUsagePriceModel,
) []NewProjectPlacement {
	result := make([]NewProjectPlacement, 0, len(ids))
	for _, id := range ids {
		detail, ok := details.Get(id)
		if !ok {
			continue
		}
		model := priceModel(id)
		result = append(result, NewProjectPlacement{
			ID:                  detail.ID,
			Name:                detail.Name,
			Title:               detail.Title,
			Description:         detail.Description,
			StorageMBMonthCents: model.StorageMBMonthCents.String(),
			EgressMBCents:       model.EgressMBCents.String(),
		})
	}
	return result
}

// NewUserIDRateLimiter constructs a RateLimiter that limits based on user ID.
func NewUserIDRateLimiter(config web.RateLimiterConfig, log *zap.Logger) *web.RateLimiter {
	return web.NewRateLimiter(config, log, getUserIDFromContext)
}

func getUserIDFromContext(r *http.Request) (string, error) {
	user, err := console.GetUser(r.Context())
	if err != nil {
		return "", err
	}
	return user.ID.String(), nil
}

// responseWriterStatusCode is a wrapper of an http.ResponseWriter to track the
// response status code for having access to it after calling
// http.ResponseWriter.WriteHeader.
type responseWriterStatusCode struct {
	http.ResponseWriter
	code int
}

func (w *responseWriterStatusCode) WriteHeader(code int) {
	w.code = code
	w.ResponseWriter.WriteHeader(code)
}

// newTraceRequestMiddleware returns middleware for tracing each request to a
// registered endpoint through Monkit.
//
// It also log in INFO level each request.
func newTraceRequestMiddleware(log *zap.Logger, root *mux.Router) mux.MiddlewareFunc {
	log = log.Named("trace-request-middleware")

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			begin := time.Now()
			ctx := r.Context()
			respWCode := responseWriterStatusCode{ResponseWriter: w, code: 0}
			defer func() {
				// Preallocate the maximum fields that we are going to use for avoiding
				// reallocations
				fields := make([]zapcore.Field, 0, 6)
				fields = append(fields,
					zap.String("method", r.Method),
					zap.String("uri", r.RequestURI),
					zap.String("ip", getClientIP(r)),
					zap.Int("response_code", respWCode.code),
					zap.Duration("elapse", time.Since(begin)),
				)

				span := monkit.SpanFromCtx(ctx)
				if span != nil {
					fields = append(fields, zap.Int64("trace_id", span.Trace().Id()))
				}

				log.Info("client HTTP request", fields...)
			}()

			match := mux.RouteMatch{}
			root.Match(r, &match)

			pathTpl, err := match.Route.GetPathTemplate()
			if err != nil {
				log.Warn("error when getting the route template path",
					zap.Error(err), zap.String("request_uri", r.RequestURI),
				)
				next.ServeHTTP(&respWCode, r)
				return
			}

			// Limit the values accepted as an HTTP method for avoiding to create an
			// unbounded amount of metrics.
			boundMethod := r.Method
			switch r.Method {
			case http.MethodDelete:
			case http.MethodGet:
			case http.MethodHead:
			case http.MethodOptions:
			case http.MethodPatch:
			case http.MethodPost:
			case http.MethodPut:
			default:
				boundMethod = "INVALID"
			}

			stop := mon.TaskNamed("visit_task", monkit.NewSeriesTag("path", pathTpl), monkit.NewSeriesTag("method", boundMethod))(&ctx)
			r = r.WithContext(ctx)

			defer func() {
				var err error
				if respWCode.code >= http.StatusBadRequest {
					err = fmt.Errorf("%d", respWCode.code)
				}

				stop(&err)
				// Count the status codes returned by each endpoint.
				mon.Event("visit_event_by_code",
					monkit.NewSeriesTag("path", pathTpl),
					monkit.NewSeriesTag("method", boundMethod),
					monkit.NewSeriesTag("code", strconv.Itoa(respWCode.code)),
				)
			}()

			// Count the requests to each endpoint.
			mon.Event("visit_event", monkit.NewSeriesTag("path", pathTpl), monkit.NewSeriesTag("method", boundMethod))

			next.ServeHTTP(&respWCode, r)
		})
	}
}

// newBodyLimiterMiddleware returns a middleware that places a length limit on each request's body.
func newBodyLimiterMiddleware(log *zap.Logger, limit memory.Size) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > limit.Int64() {
				web.ServeJSONError(r.Context(), log, w, http.StatusRequestEntityTooLarge, errs.New("Request body is too large"))
				return
			}

			r.Body = http.MaxBytesReader(w, r.Body, limit.Int64())
			next.ServeHTTP(w, r)
		})
	}
}

// apiAuth exposes methods to control authentication process for each generated API endpoint.
type apiAuth struct {
	server *Server
}

// IsAuthenticated checks if request is performed with all needed authorization credentials.
func (a *apiAuth) IsAuthenticated(ctx context.Context, r *http.Request, isCookieAuth, isKeyAuth bool) (_ context.Context, err error) {
	if isCookieAuth && isKeyAuth {
		ctx, err = a.cookieAuth(ctx, r)
		if err != nil {
			ctx, err = a.keyAuth(ctx, r)
			if err != nil {
				return nil, err
			}
		}
	} else if isCookieAuth {
		ctx, err = a.cookieAuth(ctx, r)
		if err != nil {
			return nil, err
		}
	} else if isKeyAuth {
		ctx, err = a.keyAuth(ctx, r)
		if err != nil {
			return nil, err
		}
	}

	return ctx, nil
}

// cookieAuth returns an authenticated context by session cookie.
func (a *apiAuth) cookieAuth(ctx context.Context, r *http.Request) (context.Context, error) {
	tokenInfo, err := a.server.cookieAuth.GetToken(r)
	if err != nil {
		return nil, err
	}

	newCtx, _, err := a.server.service.TokenAuth(ctx, tokenInfo.Token, time.Now())
	return newCtx, err
}

// cookieAuth returns an authenticated context by api key.
func (a *apiAuth) keyAuth(ctx context.Context, r *http.Request) (context.Context, error) {
	authToken := r.Header.Get("Authorization")
	split := strings.Split(authToken, "Bearer ")
	if len(split) != 2 {
		return ctx, errs.New("authorization key format is incorrect. Should be 'Bearer <key>'")
	}

	return a.server.service.KeyAuth(ctx, split[1], time.Now())
}

// RemoveAuthCookie indicates to the client that the authentication cookie should be removed.
func (a *apiAuth) RemoveAuthCookie(w http.ResponseWriter) {
	a.server.cookieAuth.RemoveTokenCookie(w)
}

// apiCORS exposes methods to control CORS process for each generated API endpoint.
type apiCORS struct {
	server *Server
}

// Handle sets the necessary CORS headers for the request and checks if the request is an OPTIONS preflight request.
func (c *apiCORS) Handle(w http.ResponseWriter, r *http.Request) (isPreflight bool) {
	w.Header().Set("Access-Control-Allow-Origin", strings.Trim(c.server.config.ExternalAddress, "/"))
	w.Header().Set("Access-Control-Allow-Credentials", "true")
	w.Header().Set("Access-Control-Allow-Headers", "Accept, Content-Type, Content-Length, Accept-Encoding, X-CSRF-Token, Authorization")
	w.Header().Set("Access-Control-Expose-Headers", "*, Authorization")

	if r.Method == http.MethodOptions {
		match := &mux.RouteMatch{}
		if c.server.router.Match(r, match) {
			methods, err := match.Route.GetMethods()
			if err == nil && len(methods) > 0 {
				w.Header().Set("Access-Control-Allow-Methods", strings.Join(methods, ", "))
			}
		}
		return true
	}

	return false
}

// ProductPriceSummaries represents a list of product price summaries.
type ProductPriceSummaries []string

// CreateProductPriceSummaries creates ProductPriceSummaries from config.
func CreateProductPriceSummaries(overrides paymentsconfig.ProductPriceOverrides) (ProductPriceSummaries, error) {
	var res ProductPriceSummaries
	productModels, err := overrides.ToModels()
	if err != nil {
		return nil, err
	}

	for _, model := range productModels {
		if model.PriceSummary != "" {
			res = append(res, model.PriceSummary)
		}
	}
	return res, nil
}
