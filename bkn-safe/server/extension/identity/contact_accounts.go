// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package identity

import "gorm.io/gorm"

// ContactAccountLookup returns the accounts users have on an outside platform, by user id.
type ContactAccountLookup interface {
	ContactAccounts(db *gorm.DB, platform string, userIDs []string) (map[string]string, error)
}

// ContactAccounts asks the optional identity extension. Core keeps no such accounts, so without the
// extension nobody has one. Install the lookup as a GORM plugin named "external-contact-accounts".
func ContactAccounts(db *gorm.DB, platform string, userIDs []string) (map[string]string, error) {
	lookup, _ := db.Plugins["external-contact-accounts"].(ContactAccountLookup)
	if lookup == nil {
		return nil, nil
	}
	return lookup.ContactAccounts(db, platform, userIDs)
}
