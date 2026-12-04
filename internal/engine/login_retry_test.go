package engine

import (
	"context"
	"testing"
)

// phpBB rejects the login form when its one-shot token no longer matches the
// session ("The submitted form was invalid"), and the answer says nothing
// about the credentials. A new browser usually fixes it, so the connector
// closes the rejected one and runs the steps again instead of failing the run
// or asking the operator for a new cookie.
func TestPersistentSessionLoginRetriesOnceWithAFreshBrowser(t *testing.T) {
	fake := newFakeFlareSolverr(t)
	fake.pages["https://site.invalid/ucp.php?mode=login"] = `<html><form action="./ucp.php?mode=login"><input type="hidden" name="form_token" value="synthetic-token"><input type="hidden" name="sid" value="synthetic-sid"></form></html>`
	fake.pages["https://site.invalid/search.php?keywords=Reacher"] = `<html><ul><li class="row"><a class="topictitle" href="/viewtopic.php?t=1">Reacher - Stagione 3</a></li></ul></html>`
	fake.postSequence = []string{
		`<html><div class="error">The submitted form was invalid. Try submitting again.</div></html>`,
		`<html><a class="logout" href="/ucp.php?mode=logout">Logout</a></html>`,
	}

	connector := newSessionConnector(t, fake, newDefinitionClock())
	items, err := connector.Search(context.Background(), SearchRequest{Mode: ModeSearch, Query: "Reacher"})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("items = %+v, want the search to continue after the retry", items)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.created != 2 {
		t.Errorf("sessions created = %d, want 2 (rejected browser plus the retry)", fake.created)
	}
	if len(fake.destroy) != 1 {
		t.Errorf("destroyed = %v, want the rejected browser closed once", fake.destroy)
	}
	if len(fake.postSequence) != 0 {
		t.Errorf("unused POST answers = %v", fake.postSequence)
	}
}

// Only a token/form rejection may spend a second login: a wrong password or a
// disabled account is a real answer and a new browser would repeat it.
func TestFormTokenRejectedOnlyMatchesTokenFailures(t *testing.T) {
	for _, message := range []string{
		"Il form inviato non è valido. Prova a inviarlo di nuovo.",
		"The submitted form was invalid. Try submitting again.",
		"CSRF token mismatch",
		"The form token has expired",
	} {
		if !formTokenRejected(message) {
			t.Errorf("%q is not recognised as a token rejection", message)
		}
	}
	for _, message := range []string{
		"",
		"La password inserita non è corretta.",
		"Il nome utente inserito non è corretto.",
		"The specified username is currently inactive.",
		"Invalid username or password.",
	} {
		if formTokenRejected(message) {
			t.Errorf("%q is treated as a token rejection", message)
		}
	}
}
