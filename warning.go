package backend

// safeWarn isolates builder warning code after SDK custody and outcomes settle.
func safeWarn(warn func(string), message string) {
	if warn == nil {
		return
	}
	defer func() { _ = recover() }()
	warn(message)
}

const (
	warningDeliveryFailed = "delivery_failed"
	warningEventsUnsent   = "analytics events were not sent: use SignProductEvents and SendProductEvents for responses without in-band usage."
)
