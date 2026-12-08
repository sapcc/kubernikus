package auth

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sapcc/kubernikus/pkg/api/models"
	"github.com/sapcc/kubernikus/pkg/api/spec"
)

func TestAuthorizer(t *testing.T) {

	admin := models.Principal{
		ID:      "test",
		Name:    "Test Mc Dougle",
		Domain:  "TestDomain",
		Account: "testaccount",
		Roles:   []string{"kubernetes_admin"},
	}
	user := models.Principal{
		ID:      "test",
		Name:    "Test Mc Dougle",
		Domain:  "TestDomain",
		Account: "testaccount",
		Roles:   []string{"kubernetes_member"},
	}
	document, err := spec.Spec()
	assert.NoError(t, err)
	rules, err := LoadPolicy("../../../etc/policy.json")
	assert.NoError(t, err)
	authorizer, err := NewOsloPolicyAuthorizer(document, rules, nil)
	assert.NoError(t, err)

	req := httptest.NewRequest("GET", "/api/v1/clusters", nil)
	assert.NoError(t, authorizer.Authorize(req, &admin), "admin can list clusters")
	assert.NoError(t, authorizer.Authorize(req, &user), "user can list clusters")

	req = httptest.NewRequest("POST", "/api/v1/clusters", nil)
	assert.NoError(t, authorizer.Authorize(req, &admin), "admin can create clusters")
	assert.Error(t, authorizer.Authorize(req, &user), "user can not create clusters")
}

func TestAuthorizerFreeze(t *testing.T) {
	// policy-ccadmin.json also requires the ccadmin or Default domain
	admin := models.Principal{Account: "testaccount", Domain: "ccadmin", Roles: []string{"kubernetes_admin"}}
	user := models.Principal{Account: "testaccount", Domain: "ccadmin", Roles: []string{"kubernetes_member"}}
	document, err := spec.Spec()
	assert.NoError(t, err)

	for _, policy := range []string{"../../../etc/policy.json", "../../../etc/policy-ccadmin.json"} {
		rules, err := LoadPolicy(policy)
		assert.NoError(t, err)
		authorizer, err := NewOsloPolicyAuthorizer(document, rules, nil)
		assert.NoError(t, err)

		for _, action := range []string{"freeze", "unfreeze", "handover"} {
			req := httptest.NewRequest("POST", "/api/v1/clusters/nase/"+action, nil)
			assert.NoError(t, authorizer.Authorize(req, &admin), "%s: admin can %s clusters", policy, action)
			assert.Error(t, authorizer.Authorize(req, &user), "%s: user can not %s clusters", policy, action)
		}
	}
}
