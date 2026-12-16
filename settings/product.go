package settings

import "fmt"

// Product defines retained-data and metadata-index policy. Zero values preserve
// conservative defaults when upgrading an existing database.
type Product struct {
	TrashDays           int   `json:"trashDays"`
	TrashBytes          int64 `json:"trashBytes"`
	HistoryDays         int   `json:"historyDays"`
	HistoryVersions     int   `json:"historyVersions"`
	HistoryBytes        int64 `json:"historyBytes"`
	QuarantineDays      int   `json:"quarantineDays"`
	QuarantineBytes     int64 `json:"quarantineBytes"`
	AutoQuarantine      bool  `json:"autoQuarantine"`
	DownloadHours       int   `json:"downloadHours"`
	CatalogEntries      int   `json:"catalogEntries"`
	CatalogBytes        int64 `json:"catalogBytes"`
	ReconcileMinutes    int   `json:"reconcileMinutes"`
	RequestFileBytes    int64 `json:"requestFileBytes"`
	RequestDays         int   `json:"requestDays"`
	TokenDays           int   `json:"tokenDays"`
	TokenRequestsMinute int   `json:"tokenRequestsMinute"`
}

func (p Product) Effective() Product {
	if p.TrashDays == 0 {
		p.TrashDays = 30
	}
	if p.TrashBytes == 0 {
		p.TrashBytes = 100 << 30
	}
	if p.HistoryDays == 0 {
		p.HistoryDays = 30
	}
	if p.HistoryVersions == 0 {
		p.HistoryVersions = 10
	}
	if p.HistoryBytes == 0 {
		p.HistoryBytes = 100 << 30
	}
	if p.QuarantineDays == 0 {
		p.QuarantineDays = 30
	}
	if p.QuarantineBytes == 0 {
		p.QuarantineBytes = 20 << 30
	}
	if p.DownloadHours == 0 {
		p.DownloadHours = 24
	}
	if p.CatalogEntries == 0 {
		p.CatalogEntries = 1000000
	}
	if p.CatalogBytes == 0 {
		p.CatalogBytes = 512 << 20
	}
	if p.ReconcileMinutes == 0 {
		p.ReconcileMinutes = 10
	}
	if p.RequestFileBytes == 0 {
		p.RequestFileBytes = 20 << 30
	}
	if p.RequestDays == 0 {
		p.RequestDays = 30
	}
	if p.TokenDays == 0 {
		p.TokenDays = 30
	}
	if p.TokenRequestsMinute == 0 {
		p.TokenRequestsMinute = 240
	}
	return p
}
func (p Product) Validate() error {
	if p.TrashDays < 0 || p.TrashDays > 3650 || p.TrashBytes < 0 || p.HistoryDays < 0 || p.HistoryDays > 3650 || p.HistoryVersions < 0 || p.HistoryVersions > 1000 || p.HistoryBytes < 0 || p.QuarantineDays < 0 || p.QuarantineDays > 3650 || p.QuarantineBytes < 0 || p.DownloadHours < 0 || p.DownloadHours > 8760 || p.CatalogEntries < 0 || p.CatalogEntries > 10000000 || p.CatalogBytes < 0 || p.ReconcileMinutes < 0 || p.ReconcileMinutes > 1440 || p.RequestFileBytes < 0 || p.RequestDays < 0 || p.RequestDays > 365 || p.TokenDays < 0 || p.TokenDays > 365 || p.TokenRequestsMinute < 0 || p.TokenRequestsMinute > 100000 {
		return fmt.Errorf("invalid retention, index, request or token policy")
	}
	return nil
}
