package db

import (
	"context"
	"time"

	"gorm.io/gorm/clause"
)

func (self *database) ListEgressRules(ctx context.Context) ([]*EgressRule, error) {
	var models []EgressRule
	if err := self.db.WithContext(ctx).Order("host, port").Find(&models).Error; err != nil {
		return nil, err
	}
	results := make([]*EgressRule, 0, len(models))
	for index := range models {
		results = append(results, &models[index])
	}
	return results, nil
}

// AddEgressRule inserts the rule, returning false when the same host and port
// is already allowed, in which case the existing row is left untouched.
func (self *database) AddEgressRule(ctx context.Context, host string, port uint16, createdBy string) (bool, error) {
	result := self.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&EgressRule{
		Host:      host,
		Port:      port,
		CreatedAt: time.Now().In(time.Local),
		CreatedBy: createdBy,
	})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}

// DeleteEgressRule returns false when no such rule existed.
func (self *database) DeleteEgressRule(ctx context.Context, host string, port uint16) (bool, error) {
	result := self.db.WithContext(ctx).Where("host = ? AND port = ?", host, port).Delete(&EgressRule{})
	if result.Error != nil {
		return false, result.Error
	}
	return result.RowsAffected > 0, nil
}
