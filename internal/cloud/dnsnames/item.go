package dnsnames

import "time"

// Item is one thing a user has to do or to wait for before a feature works, such as a record he adds at his DNS provider.
// Names, certificates and apps all answer it in this form, and the consoles show them in one place.
type Item struct {
	ID        string       `json:"id"`
	Kind      string       `json:"kind"`
	Required  bool         `json:"required"`
	Title     string       `json:"title"`
	Values    []LabelValue `json:"values,omitempty"` // to copy
	State     string       `json:"state"`
	CheckedAt *time.Time   `json:"checkedAt,omitempty"`
	Message   string       `json:"message,omitempty"`
}

// LabelValue is a text to copy, and what it is.
type LabelValue struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// ItemWaiting is the state of an item that is not done yet.
const ItemWaiting = "WAITING"
