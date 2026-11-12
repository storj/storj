// Copyright (C) 2019 Storj Labs, Inc.
// See LICENSE for copying information.

package payments

import (
	"time"

	"github.com/shopspring/decimal"

	"storj.io/common/storj"
	"storj.io/common/uuid"
	"storj.io/storj/satellite/accounting"
)

// ProjectCharge contains project usage and how much it will cost at the end of the month.
type ProjectCharge struct {
	accounting.ProjectUsage

	// StorageMBMonthCents is how many cents we should pay for storing MB*months.
	StorageMBMonthCents int64 `json:"storagePrice"`
	// EgressMBCents is how many cents we should pay for megabytes of egress.
	EgressMBCents int64 `json:"egressPrice"`
	// SegmentMonthCents is how many cents we should pay for objects count.
	SegmentMonthCents int64 `json:"segmentPrice"`
}

// ProductCharge contains product usage and how much it will cost at the end of the month.
type ProductCharge struct {
	accounting.ProjectUsage
	ProductUsagePriceModel

	// StorageMBMonthCents is how many cents we should pay for storing MB*months.
	StorageMBMonthCents int64 `json:"storagePrice"`
	// EgressMBCents is how many cents we should pay for megabytes of egress.
	EgressMBCents int64 `json:"egressPrice"`
	// SegmentMonthCents is how many cents we should pay for objects count.
	SegmentMonthCents int64 `json:"segmentPrice"`
	// SmallObjectFeeMBMonthCents is how many cents we should pay for remainder storage MB*months.
	SmallObjectFeeMBMonthCents int64 `json:"smallObjectFeePrice"`
	// MinimumRetentionFeeMBMonthCents is how many cents we should pay for minimum retention remainder MB*months.
	MinimumRetentionFeeMBMonthCents int64 `json:"minimumRetentionFeePrice"`
	// DiscountCents is how many cents the product discount takes off the charges above.
	DiscountCents int64 `json:"discountPrice"`
	// Placements are the placements whose usage the charge is for, in ascending order.
	Placements []storj.PlacementConstraint `json:"-"`
}

// MinimumStorageCharge contains how a product's minimum storage changes the charges for a customer's storage
// of the product across all their projects, and how much it will cost at the end of the month: the storage
// that tops it up to the minimum, or the extra price of the storage above the minimum.
type MinimumStorageCharge struct {
	ProductID           int32           `json:"productID"`
	ProductName         string          `json:"productName"`
	MinimumStorageBytes int64           `json:"minimumStorageBytes"`
	DiscountPercent     decimal.Decimal `json:"discountPercent"`
	// Storage is how many byte-hours of storage the minimum adds.
	Storage float64 `json:"storage"`
	// StorageMBMonthCents is how many cents we should pay for the storage.
	StorageMBMonthCents int64 `json:"storagePrice"`
	// OverageStorage is how many byte-hours of storage are above the minimum.
	OverageStorage float64 `json:"overageStorage"`
	// OverageExtraCents is how many cents more than the storage price storage above the minimum costs per MB-month.
	OverageExtraCents decimal.Decimal `json:"overageExtraCents"`
	// OverageMBMonthCents is how many cents more than the storage price we should pay for the storage above the minimum.
	OverageMBMonthCents int64 `json:"overagePrice"`
	// DiscountCents is how many cents the product discount takes off the charges above.
	DiscountCents int64 `json:"discountPrice"`
}

// DiscountCents returns how many cents discountPercent takes off amountCents, rounded to the nearest cent.
func DiscountCents(amountCents int64, discountPercent decimal.Decimal) int64 {
	return decimal.NewFromInt(amountCents).Mul(discountPercent).Div(decimal.NewFromInt(100)).Round(0).IntPart()
}

// ProjectChargesResponse represents a collection of project usage charges grouped by project ID and partner name.
// It is implemented as a map of project public IDs to a nested map of partner names to ProjectCharge structs.
//
// The values of the inner map are ProjectCharge structs which contain information about the charges associated
// with a particular project-partner combination.
type ProjectChargesResponse map[uuid.UUID]map[string]ProjectCharge

// ProductChargesResponse represents a collection of project usage charges grouped by project ID and product ID.
// It is implemented as a map of project public IDs to a nested map of product IDs to ProductCharge structs.
//
// The values of the inner map are ProductCharge structs which contain information about the charges associated
// with a particular project-product combination.
type ProductChargesResponse map[uuid.UUID]map[int32]ProductCharge

// ProjectUsagePriceModel represents price model for project usage.
type ProjectUsagePriceModel struct {
	StorageMBMonthCents decimal.Decimal `json:"storageMBMonthCents"`
	EgressMBCents       decimal.Decimal `json:"egressMBCents"`
	SegmentMonthCents   decimal.Decimal `json:"segmentMonthCents"`
	EgressDiscountRatio float64         `json:"egressDiscountRatio"`
}

// UsageCost contains the cost in cents for some usage.
type UsageCost struct {
	Storage decimal.Decimal
	Egress  decimal.Decimal
	Segment decimal.Decimal
}

// ProjectUsage is an alias for accounting.ProjectUsage to avoid import cycles.
type ProjectUsage = accounting.ProjectUsage

// ProductUsagePriceModel represents price model for product ID and usage price.
type ProductUsagePriceModel struct {
	ProductID                int32           `json:"productID"`
	ProductName              string          `json:"productName"`
	ProductShortName         string          `json:"productShortName"`
	StorageSKU               string          `json:"-"`
	EgressSKU                string          `json:"-"`
	SegmentSKU               string          `json:"-"`
	SmallObjectFeeCents      decimal.Decimal `json:"smallObjectFeeCents"`
	MinimumRetentionFeeCents decimal.Decimal `json:"minimumRetentionFeeCents"`
	SmallObjectFeeSKU        string          `json:"-"`
	MinimumRetentionFeeSKU   string          `json:"-"`
	// LicenseFeeCents is the price in cents of a single license seat per month.
	LicenseFeeCents decimal.Decimal `json:"licenseFeeCents"`
	LicenseFeeSKU   string          `json:"-"`
	// EgressOverageMode when true, we show both included egress and overage egress in the invoice.
	EgressOverageMode bool   `json:"egressOverageMode"`
	IncludedEgressSKU string `json:"-"`
	// StorageRemainderBytes is the minimum size in bytes that objects should be counted as.
	// Objects smaller than this value will be counted as this value for billing purposes.
	StorageRemainderBytes int64 `json:"storageRemainderBytes"`
	// MinimumRetentionDuration is the minimum retention period for objects.
	// Objects deleted before this period will be charged for the remaining time using MinimumRetentionFeeCents.
	MinimumRetentionDuration time.Duration `json:"minimumRetentionDuration"`
	// UseGBUnits when true, invoice line items will use GB units instead of MB units.
	UseGBUnits bool `json:"-"`
	// PriceSummary will be displayed on the Pro Account info card in the UI.
	PriceSummary string `json:"-"`
	// DiscountPercent is the percentage taken off the product's usage charges, e.g. 25 for 25%.
	DiscountPercent decimal.Decimal `json:"discountPercent"`
	// MinimumStorageBytes is the least storage, in bytes stored for a month, that a customer with
	// storage of the product is billed for across all their projects. 0 means no minimum.
	MinimumStorageBytes int64 `json:"minimumStorageBytes"`
	// StorageOverageCents is the price in cents of storage above MinimumStorageBytes per MB-month.
	// 0 means it is priced at StorageMBMonthCents like the rest of the storage.
	StorageOverageCents decimal.Decimal `json:"-"`
	StorageOverageSKU   string          `json:"-"`
	ProjectUsagePriceModel
}
