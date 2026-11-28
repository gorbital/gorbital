package usecase

import "context"

// DeleteRecord removes one record when the policy lets the caller change
// it. It reads the record first, because the policy decides on the record
// and not on its ID, and it does so in one transaction with the row
// locked, so the record can't change between the policy's answer and the
// delete.
func (s *Service) DeleteRecord(ctx context.Context, id string) error {
	err := s.store.InTx(ctx, func(tx Store) error {
		record, err := tx.SelectRecord(ctx, id, true)
		if err != nil {
			return err
		}
		if err := s.policy.CanWrite(ctx, record); err != nil {
			return err
		}
		return tx.DeleteRecord(ctx, id)
	})
	if err != nil {
		return storeError("delete", err)
	}
	s.audit(ctx, ActionDeleted, id, nil)
	return nil
}
