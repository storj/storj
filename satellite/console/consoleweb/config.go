// Copyright (C) 2023 Storj Labs, Inc.
// See LICENSE for copying information.

package consoleweb

import (
	"encoding/json"
	"time"

	"storj.io/common/memory"
	"storj.io/storj/satellite/console"
)

// FrontendConfig holds the configuration for the satellite frontend.
type FrontendConfig struct {
	ExternalAddress                        string                      `json:"externalAddress"`
	SatelliteName                          string                      `json:"satelliteName"`
	SatelliteNodeURL                       string                      `json:"satelliteNodeURL"`
	StripePublicKey                        string                      `json:"stripePublicKey"`
	PartneredSatellites                    []PartneredSatellite        `json:"partneredSatellites"`
	DefaultProjectLimit                    int                         `json:"defaultProjectLimit"`
	GeneralRequestURL                      string                      `json:"generalRequestURL"`
	ProjectLimitsIncreaseRequestURL        string                      `json:"projectLimitsIncreaseRequestURL"`
	GatewayCredentialsRequestURL           string                      `json:"gatewayCredentialsRequestURL"`
	IsBetaSatellite                        bool                        `json:"isBetaSatellite"`
	DocumentationURL                       string                      `json:"documentationURL"`
	CouponCodeBillingUIEnabled             bool                        `json:"couponCodeBillingUIEnabled"`
	LinksharingURL                         string                      `json:"linksharingURL"`
	PublicLinksharingURL                   string                      `json:"publicLinksharingURL"`
	PathwayOverviewEnabled                 bool                        `json:"pathwayOverviewEnabled"`
	Captcha                                console.CaptchaConfig       `json:"captcha"`
	DefaultPaidStorageLimit                memory.Size                 `json:"defaultPaidStorageLimit"`
	DefaultPaidBandwidthLimit              memory.Size                 `json:"defaultPaidBandwidthLimit"`
	InactivityTimerEnabled                 bool                        `json:"inactivityTimerEnabled"`
	InactivityTimerDuration                int                         `json:"inactivityTimerDuration"`
	InactivityTimerViewerEnabled           bool                        `json:"inactivityTimerViewerEnabled"`
	OptionalSignupSuccessURL               string                      `json:"optionalSignupSuccessURL"`
	HomepageURL                            string                      `json:"homepageURL"`
	DepositToken                           console.DepositToken        `json:"depositToken"`
	PasswordMinimumLength                  int                         `json:"passwordMinimumLength"`
	PasswordMaximumLength                  int                         `json:"passwordMaximumLength"`
	ABTestingEnabled                       bool                        `json:"abTestingEnabled"`
	PricingPackagesEnabled                 bool                        `json:"pricingPackagesEnabled"`
	NeededTransactionConfirmations         int                         `json:"neededTransactionConfirmations"`
	DepositBonusRate                       int64                       `json:"depositBonusRate"`
	BillingFeaturesEnabled                 bool                        `json:"billingFeaturesEnabled"`
	UnregisteredInviteEmailsEnabled        bool                        `json:"unregisteredInviteEmailsEnabled"`
	LimitIncreaseRequestEnabled            bool                        `json:"limitIncreaseRequestEnabled"`
	SignupActivationCodeEnabled            bool                        `json:"signupActivationCodeEnabled"`
	AllowedUsageReportDateRange            time.Duration               `json:"allowedUsageReportDateRange"`
	EnableRegionTag                        bool                        `json:"enableRegionTag"`
	EmissionImpactViewEnabled              bool                        `json:"emissionImpactViewEnabled"`
	SegmentsUIEnabled                      bool                        `json:"segmentsUIEnabled"`
	DaysBeforeTrialEndNotification         int                         `json:"daysBeforeTrialEndNotification"`
	AnalyticsEnabled                       bool                        `json:"analyticsEnabled"`
	ObjectBrowserKeyNamePrefix             string                      `json:"objectBrowserKeyNamePrefix"`
	ObjectBrowserKeyLifetime               time.Duration               `json:"objectBrowserKeyLifetime"`
	MaxNameCharacters                      int                         `json:"maxNameCharacters"`
	BillingInformationTabEnabled           bool                        `json:"billingInformationTabEnabled"`
	SatelliteManagedEncryptionEnabled      bool                        `json:"satelliteManagedEncryptionEnabled"`
	ManagedEncryptionPathEncryptionEnabled bool                        `json:"managedEncryptionPathEncryptionEnabled"`
	AccessCreationViaAPIEnabled            bool                        `json:"accessCreationViaAPIEnabled"`
	BucketCreationViaAPIEnabled            bool                        `json:"bucketCreationViaAPIEnabled"`
	HideProjectEncryptionOptions           bool                        `json:"hideProjectEncryptionOptions"`
	EmailChangeFlowEnabled                 bool                        `json:"emailChangeFlowEnabled"`
	SelfServeAccountDeleteEnabled          bool                        `json:"selfServeAccountDeleteEnabled"`
	DeleteProjectEnabled                   bool                        `json:"deleteProjectEnabled"`
	NoLimitsUiEnabled                      bool                        `json:"noLimitsUiEnabled"`
	DomainsPageEnabled                     bool                        `json:"domainsPageEnabled"`
	ActiveSessionsViewEnabled              bool                        `json:"activeSessionsViewEnabled"`
	VersioningUIEnabled                    bool                        `json:"versioningUIEnabled"`
	ObjectLockUIEnabled                    bool                        `json:"objectLockUIEnabled"`
	ValdiSignUpURL                         string                      `json:"valdiSignUpURL"`
	SsoEnabled                             bool                        `json:"ssoEnabled"`
	GeneralSsoEnabled                      bool                        `json:"generalSsoEnabled"`
	GeneralSsoProviders                    []string                    `json:"generalSsoProviders"`
	PrimaryAuthLoginURL                    string                      `json:"primaryAuthLoginURL"`
	PrimaryAuthLogoutURL                   string                      `json:"primaryAuthLogoutURL"`
	SelfServePlacementSelectEnabled        bool                        `json:"selfServePlacementSelectEnabled"`
	CSRFToken                              string                      `json:"csrfToken"`
	BillingStripeCheckoutEnabled           bool                        `json:"billingStripeCheckoutEnabled"`
	MaxAddFundsAmount                      int                         `json:"maxAddFundsAmount"`
	MinAddFundsAmount                      int                         `json:"minAddFundsAmount"`
	DownloadPrefixEnabled                  bool                        `json:"downloadPrefixEnabled"`
	ZipDownloadLimit                       int                         `json:"zipDownloadLimit"`
	RestAPIKeysUIEnabled                   bool                        `json:"restAPIKeysUIEnabled"`
	RestAPIKeysDocLink                     string                      `json:"restAPIKeysDocLink"`
	LiveCheckBadPasswords                  bool                        `json:"liveCheckBadPasswords"`
	ZkSyncContractAddress                  string                      `json:"zkSyncContractAddress"`
	NewDetailedUsageReportEnabled          bool                        `json:"newDetailedUsageReportEnabled"`
	MinimumCharge                          console.MinimumChargeConfig `json:"minimumCharge"`
	StorageMBMonthCents                    string                      `json:"storageMBMonthCents"`
	EgressMBCents                          string                      `json:"egressMBCents"`
	SegmentMonthCents                      string                      `json:"segmentMonthCents"`
	UpgradePayUpfrontAmount                int                         `json:"upgradePayUpfrontAmount"`
	LegacyUpgradePayUpfrontAmount          int                         `json:"legacyUpgradePayUpfrontAmount"`
	LegacyPricingUserAgents                []string                    `json:"legacyPricingUserAgents"`
	UserFeedbackEnabled                    bool                        `json:"userFeedbackEnabled"`
	UseGeneratedPrivateAPI                 bool                        `json:"useGeneratedPrivateAPI"`
	Announcement                           console.AnnouncementConfig  `json:"announcement"`
	ComputeUIEnabled                       bool                        `json:"computeUIEnabled"`
	EntitlementsEnabled                    bool                        `json:"entitlementsEnabled"`
	ShowNewPricingTiers                    bool                        `json:"showNewPricingTiers"`
	ComputeGatewayURL                      string                      `json:"computeGatewayURL"`
	PreviousPricingUpdateDate              *time.Time                  `json:"previousPricingUpdateDate"`
	ProductPriceSummaries                  []string                    `json:"productPriceSummaries"`
	ScheduleMeetingURL                     string                      `json:"scheduleMeetingURL"`
	ObjectMountTermsURL                    string                      `json:"objectMountTermsURL"`
	HideUplinkBehavior                     bool                        `json:"hideUplinkBehavior"`
	BucketLimitsUIEnabled                  bool                        `json:"bucketLimitsUIEnabled"`
	AuthMigrationModeEnabled               bool                        `json:"authMigrationModeEnabled"`
	ExternalComputeURL                     string                      `json:"externalComputeURL"`
	OpenRegistrationEnabled                bool                        `json:"openRegistrationEnabled"`
	ProjectLimitNotificationsEnabled       bool                        `json:"projectLimitNotificationsEnabled"`
	BucketEventingUIEnabled                bool                        `json:"bucketEventingUIEnabled"`
	ProjectInvitationsEnabled              bool                        `json:"projectInvitationsEnabled"`
	AccountInfoEnabledFields               []string                    `json:"accountInfoEnabledFields"`
	FreeTrialDuration                      time.Duration               `json:"freeTrialDuration"`
	OptInPopupEnabled                      bool                        `json:"optInPopupEnabled"`
	OptOutFreezeDate                       string                      `json:"optOutFreezeDate"`
	OptOutFreezeOptedOutOnly               bool                        `json:"optOutFreezeOptedOutOnly"`
	OptOutFreezeGracePeriodDays            int                         `json:"optOutFreezeGracePeriodDays"`
	NewPricingEffectiveDate                string                      `json:"newPricingEffectiveDate"`
	NewProjectTierLockEnabled              bool                        `json:"newProjectTierLockEnabled"`
	AllowedPlacementsForNewProjects        []NewProjectPlacement       `json:"allowedPlacementsForNewProjects"`

	LegacyAllowedPlacementsForNewProjects []NewProjectPlacement `json:"legacyAllowedPlacementsForNewProjects"`
}

// NewProjectPlacement holds the subset of placement to be sent in FrontendConfig.
type NewProjectPlacement struct {
	ID                  int    `json:"id"`
	Name                string `json:"name"`
	Title               string `json:"title"`
	Description         string `json:"description,omitempty"`
	StorageMBMonthCents string `json:"storageMBMonthCents,omitempty"`
	EgressMBCents       string `json:"egressMBCents,omitempty"`
}

// BrandingConfig holds branding configuration for the frontend.
type BrandingConfig struct {
	Name              string            `json:"name"`
	LogoURLs          map[string]string `json:"logoUrls"`
	FaviconURLs       map[string]string `json:"faviconUrls"`
	Colors            map[string]string `json:"colors"`
	SupportURL        string            `json:"supportUrl"`
	DocsURL           string            `json:"docsUrl"`
	HomepageURL       string            `json:"homepageUrl"`
	GetInTouchURL     string            `json:"getInTouchUrl"`
	GatewayURL        string            `json:"gatewayUrl"`
	PrivacyPolicyURL  string            `json:"privacyPolicyUrl"`
	TermsOfServiceURL string            `json:"termsOfServiceUrl"`
	FreeTrialsEnabled bool              `json:"freeTrialsEnabled"`
}

// Satellites is a configuration value that contains a list of satellite names and addresses.
// Format should be [{"name": "","address": ""],{"name": "","address": ""},...] in valid JSON format.
//
// Can be used as a flag.
type Satellites []PartneredSatellite

// PartneredSatellite contains the name and web address of a satellite.
type PartneredSatellite struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// Type implements pflag.Value.
func (*Satellites) Type() string { return "consoleweb.Satellites" }

// String is required for pflag.Value.
func (sl *Satellites) String() string {
	satellites, err := json.Marshal(*sl)
	if err != nil {
		return ""
	}

	return string(satellites)
}

// Set does validation on the configured JSON.
func (sl *Satellites) Set(s string) (err error) {
	satellites := make([]PartneredSatellite, 3)

	err = json.Unmarshal([]byte(s), &satellites)
	if err != nil {
		return err
	}

	*sl = satellites
	return
}
