package library

// Category listing with item counts (spec section 9, GET
// /api/categories).

// CategoryRow is one category with the number of available items of
// the matching kind.
type CategoryRow struct {
	ID         int64
	Kind       string // movie or series
	ExternalID string
	Name       string
	Count      int
}

// Categories returns the categories ordered by name, optionally
// limited to one kind, each with the number of available items.
func (l *Library) Categories(kind string) ([]CategoryRow, error) {
	if kind != "" && kind != "movie" && kind != "series" {
		return nil, ErrInvalidKind
	}
	rows, err := l.db.Query(`SELECT c.id, c.kind, c.external_id, c.name,
		(SELECT COUNT(*) FROM items i
		 WHERE i.category_id=c.id AND i.available=1 AND i.kind=c.kind)
		FROM categories c
		WHERE (?='' OR c.kind=?)
		ORDER BY c.name, c.id`, kind, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CategoryRow
	for rows.Next() {
		var c CategoryRow
		if err := rows.Scan(&c.ID, &c.Kind, &c.ExternalID, &c.Name, &c.Count); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}
