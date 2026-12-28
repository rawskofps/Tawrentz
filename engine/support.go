package main

import (
	"errors"
	"strings"
)

// supportURL is the page the "Donate on Ko-fi" button opens. The button stays
// hidden while this is empty. It is fixed here so the page can't open anything else.
var supportURL = "https://ko-fi.com/rawskofps"

func openSupport() error {
	if !strings.HasPrefix(supportURL, "https://") || openWeb(supportURL) != nil {
		return errors.New("The support page couldn’t be opened.")
	}
	return nil
}
