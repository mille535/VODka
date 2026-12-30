package library

// Settings are stored in the settings table (spec section 8). Keys are
// plain strings; the API validates the known keys and defaults.

const (
	SettingPlayfulMessages  = "playful_messages"
	SettingMovieTemplate    = "movie_template"
	SettingEpisodeTemplate  = "episode_template"
	SettingGlobalMax        = "global_max"
	SettingDownloadDir      = "download_dir"
)

var defaultSettings = map[string]string{
	SettingPlayfulMessages: "true",
	SettingMovieTemplate:   "Movies/{title} ({year})/{title} ({year}).{ext}",
	SettingEpisodeTemplate: "TV/{show}/Season {season:02}/{show} - S{season:02}E{episode:02} - {title}.{ext}",
	SettingGlobalMax:       "3",
}

// GetSettings returns every stored setting merged with the defaults.
func (l *Library) GetSettings() (map[string]string, error) {
	out := map[string]string{}
	for k, v := range defaultSettings {
		out[k] = v
	}
	rows, err := l.db.Query(`SELECT key, value FROM settings`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// SetSetting stores one setting, replacing any existing value.
func (l *Library) SetSetting(key, value string) error {
	unlock := l.db.WriteLock()
	defer unlock()
	_, err := l.db.Exec(`INSERT INTO settings (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
