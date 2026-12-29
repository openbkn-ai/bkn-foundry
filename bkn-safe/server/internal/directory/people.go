// Copyright openbkn.ai
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package directory

import (
	"context"
	"strings"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/extension/identity"
	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
)

// MaxPeople is the most one colleague search returns.
const MaxPeople = 20

// Person is what any signed-in user may see of a colleague.
type Person struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Account     string   `json:"account"`
	Departments []string `json:"departments"`
}

// Contact is where a user can be reached outside the platform.
type Contact struct {
	ID    string  `json:"id"`
	Name  *string `json:"name"`
	Email *string `json:"email"`
	// FeishuUserID comes from the identity extension; without it, it is null.
	FeishuUserID *string `json:"feishu_user_id"`
	Enabled      bool    `json:"enabled"`
}

var likeLiteral = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// SearchPeople finds enabled people whose name or account contains query.
func (s *Service) SearchPeople(ctx context.Context, query string, limit int) ([]Person, error) {
	like := "%" + likeLiteral.Replace(query) + "%"
	db := s.db.WithContext(ctx)
	out := []Person{}
	// The account policy is no part of the query: read on until enough people have passed it.
	for offset := 0; ; offset += limit {
		var users []model.User
		if err := withoutManagedProxyAccounts(db.Model(&model.User{})).
			Where("enabled = ? AND account_type IN ?", true, []model.AccountType{model.AccountTypeOther, model.AccountTypeIDCard}).
			Where("name LIKE ? ESCAPE '!' OR account LIKE ? ESCAPE '!'", like, like).
			Order("account").Offset(offset).Limit(limit).Find(&users).Error; err != nil {
			return nil, err
		}
		for _, user := range users {
			active, err := identity.AccountAccess(db, user.ID)
			if err != nil {
				return nil, err
			}
			if !active {
				continue
			}
			departments := []string{}
			if err := db.Model(&model.Department{}).
				Joins("JOIN user_departments ON user_departments.department_id = departments.id").
				Where("user_departments.user_id = ?", user.ID).
				Order("departments.name").Pluck("departments.name", &departments).Error; err != nil {
				return nil, err
			}
			out = append(out, Person{ID: user.ID, Name: user.Name, Account: user.Account, Departments: departments})
			if len(out) == limit {
				return out, nil
			}
		}
		if len(users) < limit {
			return out, nil
		}
	}
}

// Contacts returns the contact details of the users among ids.
func (s *Service) Contacts(ctx context.Context, ids []string) ([]Contact, error) {
	db := s.db.WithContext(ctx)
	var users []model.User
	if err := withoutManagedProxyAccounts(db.Model(&model.User{})).Where("id IN ?", ids).Order("id").Find(&users).Error; err != nil {
		return nil, err
	}
	feishu, err := identity.ContactAccounts(db, "feishu_user_id", ids)
	if err != nil {
		return nil, err
	}
	present := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	out := make([]Contact, 0, len(users))
	for _, user := range users {
		active, err := identity.AccountAccess(db, user.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, Contact{ID: user.ID, Name: present(user.Name), Email: present(user.Email),
			FeishuUserID: present(feishu[user.ID]), Enabled: user.Enabled && active})
	}
	return out, nil
}
