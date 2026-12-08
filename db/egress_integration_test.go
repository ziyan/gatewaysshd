package db_test

import (
	"testing"

	"github.com/ziyan/gatewaysshd/db/dbtest"
	"github.com/ziyan/gatewaysshd/db/migrations"
)

func TestEgressRuleAddListDelete(t *testing.T) {
	t.Parallel()
	database, release := dbtest.AcquireDatabase(t)
	defer release()

	isAdded, err := database.AddEgressRule(t.Context(), "portal.example.com", 443, "root")
	if err != nil || !isAdded {
		t.Fatalf("expected rule to be added, got %v, %v", isAdded, err)
	}
	// the same host and port again is not an error and keeps the first row
	isAdded, err = database.AddEgressRule(t.Context(), "portal.example.com", 443, "other")
	if err != nil || isAdded {
		t.Fatalf("expected duplicate rule to be ignored, got %v, %v", isAdded, err)
	}
	if _, err := database.AddEgressRule(t.Context(), "portal.example.com", 80, "root"); err != nil {
		t.Fatalf("failed to add rule: %s", err)
	}

	rules, err := database.ListEgressRules(t.Context())
	if err != nil {
		t.Fatalf("failed to list rules: %s", err)
	}
	if len(rules) != 2 || rules[0].Port != 80 || rules[1].Port != 443 || rules[1].CreatedBy != "root" {
		t.Fatalf("unexpected rules: %+v", rules)
	}

	isDeleted, err := database.DeleteEgressRule(t.Context(), "portal.example.com", 443)
	if err != nil || !isDeleted {
		t.Fatalf("expected rule to be deleted, got %v, %v", isDeleted, err)
	}
	isDeleted, err = database.DeleteEgressRule(t.Context(), "portal.example.com", 443)
	if err != nil || isDeleted {
		t.Fatalf("expected missing rule to report not deleted, got %v, %v", isDeleted, err)
	}
	rules, err = database.ListEgressRules(t.Context())
	if err != nil || len(rules) != 1 {
		t.Fatalf("unexpected rules after delete: %+v, %v", rules, err)
	}
}

// TestEgressRuleSurvivesOlderNode covers a node on an older release starting
// against the shared database: it reverts 0007, which must keep the rules.
func TestEgressRuleSurvivesOlderNode(t *testing.T) {
	t.Parallel()
	database, settings, release := dbtest.AcquireDatabaseWithSettings(t)
	defer release()

	if _, err := database.AddEgressRule(t.Context(), "portal.example.com", 443, "root"); err != nil {
		t.Fatalf("failed to add rule: %s", err)
	}
	for _, migration := range migrations.Migrations() {
		if migration.ID == "0007_add_egress_rule" {
			dbtest.ExecSQL(t, settings, migration.ReverseSQL)
		}
	}
	dbtest.ExecSQL(t, settings, `DELETE FROM "migration" WHERE id = ?`, "0007_add_egress_rule")

	if err := database.Migrate(t.Context()); err != nil {
		t.Fatalf("failed to migrate again: %s", err)
	}
	rules, err := database.ListEgressRules(t.Context())
	if err != nil || len(rules) != 1 || rules[0].Host != "portal.example.com" {
		t.Fatalf("expected the rule to survive, got %+v, %v", rules, err)
	}
}
