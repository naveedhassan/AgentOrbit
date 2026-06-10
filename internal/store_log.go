package internal

import ()

func (s *Store) InsertStateLog(executionID string, from, to ExecutionState, reason string) error {
	_, err := s.db.Exec(
		`INSERT INTO state_log (execution_id, from_state, to_state, reason, timestamp)
		 VALUES (?, ?, ?, ?, ?)`,
		executionID, from, to, reason, now().Format(timeFormat),
	)
	return err
}

func (s *Store) GetStateLog(executionID string) ([]*StateTransition, error) {
	rows, err := s.db.Query(
		`SELECT id, execution_id, from_state, to_state, COALESCE(reason,''), timestamp
		 FROM state_log WHERE execution_id = ? ORDER BY id`, executionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []*StateTransition
	for rows.Next() {
		t := &StateTransition{}
		var ts string
		if err := rows.Scan(&t.ID, &t.ExecutionID, &t.FromState, &t.ToState, &t.Reason, &ts); err != nil {
			return nil, err
		}
		t.Timestamp = parseTime(ts)
		result = append(result, t)
	}
	return result, rows.Err()
}
