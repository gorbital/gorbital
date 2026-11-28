package usecase

import (
	"context"

	"example.com/app/internal/modules/records/domain"
)

// UpdateRecordInput changes a record. Version is the version the caller read.
type UpdateRecordInput struct {
	Version int64
	Changes domain.Changes
}

// UpdateRecord changes one record when the policy lets the caller change it.
// It returns ErrRecordVersionConflict when in.Version is no longer current.
// An update that changes nothing returns the record as it is. The policy
// is asked inside the transaction, about the row it locked.
func (s *Service) UpdateRecord(ctx context.Context, id string, in UpdateRecordInput) (domain.Record, error) {
	var updated domain.Record
	var changed []string
	err := s.store.InTx(ctx, func(tx Store) error {
		current, err := tx.SelectRecord(ctx, id, true)
		if err != nil {
			return err
		}
		if err := s.policy.CanWrite(ctx, current); err != nil {
			return err
		}
		if current.Version != in.Version {
			return domain.ErrRecordVersionConflict
		}
		next, fields, err := current.Apply(in.Changes, s.clock())
		if err != nil {
			return err
		}
		if len(fields) == 0 {
			updated = current
			return nil
		}
		// Asked again about the record as the update leaves it, as Create
		// asks about a new one: the caller may change this record, but not
		// into one they couldn't have created.
		if err := s.policy.CanWrite(ctx, next); err != nil {
			return err
		}
		changed = fields
		updated, err = tx.UpdateRecord(ctx, next)
		return err
	})
	if err != nil {
		return domain.Record{}, storeError("update", err)
	}
	if len(changed) > 0 {
		// Field names only: values may be personal data.
		s.audit(ctx, ActionUpdated, id, map[string]any{"fields": changed})
	}
	return updated, nil
}
