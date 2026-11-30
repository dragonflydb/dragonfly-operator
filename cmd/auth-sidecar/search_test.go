/*
Copyright 2026 DragonflyDB authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/go-ldap/ldap/v3"
)

type groupSearchDirectory struct {
	request    *ldap.SearchRequest
	pagingSize uint32
	result     *ldap.SearchResult
	err        error
}

func (d *groupSearchDirectory) Bind(string, string) error {
	panic("unexpected bind")
}

func (d *groupSearchDirectory) Search(*ldap.SearchRequest) (*ldap.SearchResult, error) {
	panic("unexpected unpaged search")
}

func (d *groupSearchDirectory) SearchWithPaging(request *ldap.SearchRequest, pagingSize uint32) (*ldap.SearchResult, error) {
	d.request = request
	d.pagingSize = pagingSize
	return d.result, d.err
}

func TestSearchGroupsPaging(t *testing.T) {
	const userDN = "uid=alice,ou=people,dc=example,dc=org"
	const firstDN = "cn=writers,ou=groups,dc=example,dc=org"
	const secondDN = "cn=readers,ou=groups,dc=example,dc=org"
	cfg := config{LDAPConfig: LDAPConfig{
		TimeoutLDAPOperation:   3 * time.Second,
		GroupSearchBaseDN:      "ou=groups,dc=example,dc=org",
		GroupSearchScope:       scopeSub,
		GroupSearchFilter:      "(objectClass=groupOfNames)",
		GroupSearchAttribute:   "member",
		GroupSearchDNAttribute: "entryDN",
		GroupMappings: groupMappings{
			{GroupDN: firstDN, ACLUser: "writer"},
			{GroupDN: secondDN, ACLUser: "reader"},
		},
	}}
	entry := func(dn string) *ldap.Entry {
		return ldap.NewEntry(dn, map[string][]string{"entryDN": {dn}})
	}
	pageErr := errors.New("later page failed")
	tests := []struct {
		name    string
		result  *ldap.SearchResult
		err     error
		want    string
		wantErr error
	}{
		{"mapping order takes precedence over result order", &ldap.SearchResult{Entries: []*ldap.Entry{entry(secondDN), entry(firstDN)}}, nil, "writer", nil},
		{"later page error rejects partial match", &ldap.SearchResult{Entries: []*ldap.Entry{entry(secondDN)}}, pageErr, "", pageErr},
		{"no matching group", &ldap.SearchResult{}, nil, "", errNoGroupMapping},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			directory := &groupSearchDirectory{result: tt.result, err: tt.err}
			got, err := searchGroups(cfg, directory, userDN)
			if got != tt.want || !errors.Is(err, tt.wantErr) {
				t.Fatalf("searchGroups() = %q, %v; want %q, %v", got, err, tt.want, tt.wantErr)
			}
			request := directory.request
			if request == nil {
				t.Fatal("group search was not called")
			}
			if directory.pagingSize != 500 || request.BaseDN != cfg.GroupSearchBaseDN ||
				request.Scope != ldap.ScopeWholeSubtree || request.SizeLimit != 0 ||
				request.TimeLimit != 3 || request.Filter != cfg.groupFilter(userDN) ||
				!reflect.DeepEqual(request.Attributes, []string{cfg.GroupSearchDNAttribute}) {
				t.Errorf("unexpected paged search: size %d, request %+v", directory.pagingSize, request)
			}
		})
	}
}
