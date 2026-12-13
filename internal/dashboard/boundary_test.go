package dashboard

import (
	"testing"

	"github.com/Willpatbarr/LaminarFlow-Backend/internal/sqlguard"
)

// The layout is checked as it is written, so only this package may write it.
func TestNoSQLOutsideThisPackage(t *testing.T) {
	sqlguard.Assert(t, sqlguard.Rule{Owner: "dashboard", Tables: []string{"dashboard"}})
}
