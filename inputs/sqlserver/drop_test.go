package sqlserver

import (
	"database/sql"
	"testing"

	"flashcat.cloud/categraf/inputs"
)

// The agent drops the input, not its instances: every started instance must
// close its pools, once.
func TestDropClosesInstancePools(t *testing.T) {
	pool, err := sql.Open("mssql", "sqlserver://127.0.0.1:1?database=master")
	if err != nil {
		t.Fatal(err)
	}
	started := &Instance{pools: []*sql.DB{pool}}
	started.SetInitialized()
	input := &SQLServer{Instances: []*Instance{started, {}}}
	inputs.MayDrop(input)
	inputs.MayDrop(input)
	if err := pool.Ping(); err == nil || err.Error() != "sql: database is closed" {
		t.Fatalf("pool not closed: %v", err)
	}
}
