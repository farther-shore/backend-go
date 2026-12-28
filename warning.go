package backend

import (
	"strconv"
	"strings"
)

// safeWarn isolates builder warning code after SDK custody and outcomes settle.
func safeWarn(warn func(string), message string) {
	if warn == nil {
		return
	}
	defer func() { _ = recover() }()
	warn(message)
}

// maxWarnedNameChars is how much of a name a warning prints.
const maxWarnedNameChars = 64

// quoted is a name a builder supplied as a warning prints it: in double
// quotes with control characters escaped, so it cannot break the log line,
// and cut to its first 64 characters when it is longer.
func quoted(name string) string {
	chars := 0
	for at := range name {
		if chars == maxWarnedNameChars {
			name = name[:at] + "…"
			break
		}
		chars++
	}
	return strconv.Quote(name)
}

// quotedNames lists names in a warning.
func quotedNames(names []string) string {
	list := make([]string, len(names))
	for i, name := range names {
		list[i] = quoted(name)
	}
	return strings.Join(list, ", ")
}

const (
	warningDeliveryFailed = "delivery_failed"
	// warningNoCustomer is why a request that names no customer records no
	// event.
	warningNoCustomer = "this request names no customer to record the event for"
	// warningNotRecorded follows track("<name>") in the warning of a dropped event.
	warningNotRecorded = "was not recorded: "
	// warningPropertiesUnsent is the same sentence in every backend SDK.
	warningPropertiesUnsent = "a usage report left out its properties: they describe a measurement, " +
		"so they need a meter and values. The usage was reported."
)
