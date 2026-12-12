package controller

import (
	"time"
)

// ConditionLimits bounds the cost and duration of a Claim requirement CEL evaluation.
type ConditionLimits struct {
	CostLimit int64
	Timeout   time.Duration
}

// DefaultConditionLimits provides the default cost and timeout for each Claim requirement CEL evaluation.
var DefaultConditionLimits = ConditionLimits{CostLimit: 1000000, Timeout: time.Second}
