package test

import (
	"path/filepath"
	"testing"

	"github.com/databacker/mysql-backup/pkg/database"
	dbutil "github.com/databacker/mysql-backup/pkg/util/database"
)

func TestIntegrationVariants(t *testing.T) {
	CheckSkipIntegration(t, t.Name())
	t.Parallel()
	dc := newDockerContext(t)

	base := t.TempDir()
	tests := []struct {
		name          string
		image         string
		containerName string
		variant       dbutil.Variant
	}{
		{"mysql", mysqlImage, "mysql-detect", dbutil.VariantMySQL},
		{"maria", mariaImage, "maria-detect", dbutil.VariantMariaDB},
		{"percona", perconaImage, "percona-detect", dbutil.VariantPercona},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			container, err := startDatabase(dc, filepath.Join(base, tt.name), tt.image, tt.containerName)
			if err != nil {
				t.Fatalf("failed to start mysql container: %v", err)
			}
			if err := dc.waitForDatabase(container, mysqlRootUser, mysqlRootPass); err != nil {
				t.Fatalf("database readiness: %v", err)
			}
			dbconn := &database.Connection{
				User: mysqlRootUser,
				Pass: mysqlRootPass,
				Host: "localhost",
				Port: container.port,
			}

			db, err := dbconn.MySQL()
			if err != nil {
				t.Fatalf("failed to open connection to database: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })
			v, err := dbutil.DetectVariant(db)
			if err != nil {
				t.Errorf("error detecting database variant: %v", err)
			}
			if v != tt.variant {
				t.Errorf("expected database variant to be %s, got %s", tt.variant, v)
			}
		})
	}
}
