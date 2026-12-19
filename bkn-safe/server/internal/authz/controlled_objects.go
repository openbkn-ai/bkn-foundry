// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package authz

import (
	"strings"

	"github.com/openbkn-ai/bkn-foundry/bkn-safe/server/internal/model"
	"gorm.io/gorm"
)

// The persisted tombstone prevents a deleted object's automatic mapping from
// reviving if a different model later reuses the same identifier. A subsequent
// explicitly validated publication can replace or release the control.
func invalidateControlledObjects(tx *gorm.DB, resourceType, resourceID string) error {
	switch resourceType {
	case "object_type":
		return tx.Model(&model.ControlledObject{}).Where("object_type_ref = ?", resourceID).Update("deleted", true).Error
	case "knowledge_network":
		prefix := resourceID + "/"
		var records []model.ControlledObject
		if err := tx.Where("object_type_ref LIKE ?", prefix+"%").Find(&records).Error; err != nil {
			return err
		}
		for _, record := range records {
			// A network identifier may contain SQL LIKE wildcard characters.
			if strings.HasPrefix(record.ObjectTypeRef, prefix) {
				if err := tx.Model(&model.ControlledObject{}).Where("object_type_ref = ?", record.ObjectTypeRef).Update("deleted", true).Error; err != nil {
					return err
				}
			}
		}
	}
	return nil
}
