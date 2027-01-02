package mobilebridge

import (
	"encoding/json"
	"math"
	"strings"

	goimap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
)

// quotaUnit is what RFC 9208 counts STORAGE in.
const quotaUnit = 1024

// QuotaInfo is how much of its room a mailbox takes, in bytes.
type QuotaInfo struct {
	Used  int64 `json:"used"`
	Limit int64 `json:"limit"`
}

// QuotaJSON says how much of its room the mailbox takes, as {"used":…,"limit":…} in bytes, or {} where the server does not tell. The
// command is not sent to a server that does not offer it (RFC 9208): QQ and others answer what they do not know with an error, or not at
// all.
func (s *Session) QuotaJSON() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.usable(); err != nil {
		return "", err
	}
	if !s.client.Caps().Has(goimap.CapQuota) {
		return "{}", nil
	}
	ctx, cancel := s.operationContext(nil)
	defer cancel()
	roots, err := s.client.GetQuotaRoot("INBOX").Wait()
	if err != nil {
		return "", classify(err, ctx)
	}
	quota, ok := fullestStorage(roots)
	if !ok {
		return "{}", nil
	}
	encoded, err := json.Marshal(quota)
	if err != nil {
		return "", newError(CodeInternal, err.Error())
	}
	return string(encoded), nil
}

// fullestStorage picks the root that fills up first: a mailbox can count against several, its own and its organisation's.
func fullestStorage(roots []imapclient.QuotaData) (QuotaInfo, bool) {
	var fullest QuotaInfo
	found := false
	for _, root := range roots {
		var storage imapclient.QuotaResourceData
		for name, resource := range root.Resources {
			if strings.EqualFold(string(name), string(goimap.QuotaResourceStorage)) {
				storage = resource
			}
		}
		if storage.Limit <= 0 || storage.Usage < 0 || storage.Limit > math.MaxInt64/quotaUnit || storage.Usage > math.MaxInt64/quotaUnit {
			continue
		}
		quota := QuotaInfo{Used: storage.Usage * quotaUnit, Limit: storage.Limit * quotaUnit}
		if !found || float64(quota.Used)/float64(quota.Limit) > float64(fullest.Used)/float64(fullest.Limit) {
			fullest, found = quota, true
		}
	}
	return fullest, found
}
