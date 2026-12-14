//nolint:goconst // Keep the complete expected permission table beside its assertions.
package main

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
)

func rbacRule(group, resources, verbs string) rbacv1.PolicyRule {
	return rbacv1.PolicyRule{APIGroups: []string{group}, Resources: strings.Split(resources, ","),
		Verbs: strings.Split(verbs, ",")}
}

func controllerBaseRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		rbacRule("kubocd.kubotal.io", "releases", "get,list,watch,update"),
		rbacRule("kubocd.kubotal.io", "releases/finalizers", "update"),
		rbacRule("kubocd.kubotal.io", "releases/status,contexts/status", "update"),
		rbacRule("kubocd.kubotal.io", "contexts", "get,list,watch"),
		rbacRule("source.toolkit.fluxcd.io", "ocirepositories", "get,list,watch,create,patch,delete"),
		rbacRule("source.toolkit.fluxcd.io", "helmrepositories", "get,list,watch,create,patch,delete"),
		rbacRule("helm.toolkit.fluxcd.io", "helmreleases", "get,list,watch,create,patch,delete"),
		rbacRule("", "events", "create,patch"),
	}
}

func controllerConnectionsRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		rbacRule("kubocd.kubotal.io", "contracts,clustercontracts", "get,list,watch"),
		rbacRule("kubocd.kubotal.io", "connections,claims", "get,list,watch,create,patch,delete"),
		rbacRule("kubocd.kubotal.io", "connections/status,contracts/status,clustercontracts/status,claims/status", "patch"),
	}
}

func controllerRules(connections bool) []rbacv1.PolicyRule {
	rules := controllerBaseRules()
	if connections {
		rules = append(rules, controllerConnectionsRules()...)
	}
	return rules
}

func configRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{rbacRule("kubocd.kubotal.io", "configs", "get,list,watch")}
}

func electionRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{rbacRule("coordination.k8s.io", "leases", "get,create,update")}
}

func permissionTuples(t *testing.T, rules []rbacv1.PolicyRule) []string {
	t.Helper()
	tuples := map[string]bool{}
	add := func(tuple string) {
		if tuples[tuple] {
			t.Errorf("duplicate permission: %s", tuple)
		}
		tuples[tuple] = true
	}
	for i, rule := range rules {
		for field, values := range map[string][]string{
			"groups": rule.APIGroups, "resources": rule.Resources, "verbs": rule.Verbs, "URLs": rule.NonResourceURLs,
		} {
			sorted := slices.Sorted(slices.Values(values))
			if len(slices.Compact(sorted)) != len(values) {
				t.Errorf("rule %d has duplicate %s: %v", i, field, values)
			}
		}
		if len(rule.ResourceNames) != 0 {
			t.Errorf("rule %d unexpectedly restricts resource names: %v", i, rule.ResourceNames)
		}
		if len(rule.Verbs) == 0 || (len(rule.Resources) == 0 && len(rule.NonResourceURLs) == 0) {
			t.Errorf("empty rule: %+v", rule)
		}
		for _, group := range rule.APIGroups {
			for _, resource := range rule.Resources {
				for _, verb := range rule.Verbs {
					add(group + "/" + resource + ":" + verb)
				}
			}
		}
		for _, url := range rule.NonResourceURLs {
			for _, verb := range rule.Verbs {
				add("URL:" + url + ":" + verb)
			}
		}
	}
	return slices.Sorted(maps.Keys(tuples))
}

func assertRules(t *testing.T, got, want []rbacv1.PolicyRule) {
	t.Helper()
	actual, expected := permissionTuples(t, got), permissionTuples(t, want)
	if !slices.Equal(actual, expected) {
		t.Errorf("permissions differ:\ngot  %v\nwant %v", actual, expected)
	}
}

func assertBinding(t *testing.T, ref rbacv1.RoleRef, subjects []rbacv1.Subject, kind, role, sa, ns string) {
	t.Helper()
	wantRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: kind, Name: role}
	wantSubjects := []rbacv1.Subject{{Kind: "ServiceAccount", Name: sa, Namespace: ns}}
	if ref != wantRef || !reflect.DeepEqual(subjects, wantSubjects) {
		t.Errorf("binding got %+v %+v, want %+v %+v", ref, subjects, wantRef, wantSubjects)
	}
}

func assertRBACObjects(t *testing.T, documents map[string]string, names []string) {
	t.Helper()
	var actual []string
	for key := range documents {
		kind, _, _ := strings.Cut(key, "/")
		if slices.Contains([]string{"ServiceAccount", "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding"}, kind) {
			actual = append(actual, key)
		}
	}
	slices.Sort(actual)
	expected := slices.Sorted(slices.Values(names))
	if !slices.Equal(actual, expected) {
		t.Errorf("RBAC objects: got %v, want %v", actual, expected)
	}
}

func TestControllerChartExactRBAC(t *testing.T) {
	forbiddenPrefixes := []string{
		"/secrets:", "/configmaps:", "/pods:", "/namespaces:",
		"kubocd.kubotal.io/configs:",
		"kubocd.kubotal.io/replications:", "kubocd.kubotal.io/replications/status:",
		"kubocd.kubotal.io/clusterconnections:", "kubocd.kubotal.io/clusterconnections/status:",
	}
	connectionsForbiddenPrefixes := []string{
		"kubocd.kubotal.io/connections:", "kubocd.kubotal.io/connections/status:",
		"kubocd.kubotal.io/claims:", "kubocd.kubotal.io/claims/status:",
		"kubocd.kubotal.io/contracts:", "kubocd.kubotal.io/contracts/status:",
		"kubocd.kubotal.io/clustercontracts:", "kubocd.kubotal.io/clustercontracts/status:",
	}
	for _, names := range []struct{ release, ns, base, role, sa string }{
		{"kubocd-ctrl", "kubocd", "", "kubocd-ctrl-controller", "kubocd-ctrl-controller"},
		{"other", "installation", "custom-base", "custom-role", "custom-account"},
		{"other", "installation", "custom-base", "custom-base", "custom-base"},
	} {
		for _, connections := range []bool{false, true} {
			for _, replicas := range []int{0, 1} {
				name := fmt.Sprintf("%s/%s/connections=%t/replicas=%d",
					names.ns, names.role, connections, replicas)
				t.Run(name, func(t *testing.T) {
					docs := renderRelease(t, "kubocd-ctrl", names.release, names.ns, func(v map[string]interface{}) {
						c := v["controller"].(map[string]interface{})
						c["replicaCount"], c["baseNameOverride"] = replicas, names.base
						if names.role != "custom-base" && names.base != "" {
							c["clusterRoleName"], c["serviceAccountName"] = names.role, names.sa
						}
						c["commonAnnotations"] = map[string]interface{}{"test.example/annotation": "retained"}
						gates := c["featureGates"].(map[string]interface{})
						gates["connections"] = connections
					})
					main := &rbacv1.ClusterRole{}
					decodeStrict(t, docs, "ClusterRole", names.role, main)
					assertRules(t, main.Rules, controllerRules(connections))
					tuples := permissionTuples(t, main.Rules)
					wantTuples := 30
					if connections {
						wantTuples = 52
					}
					if len(tuples) != wantTuples {
						t.Errorf("got %d ClusterRole permission tuples, want %d", len(tuples), wantTuples)
					}
					for _, tuple := range tuples {
						for _, forbidden := range forbiddenPrefixes {
							if strings.HasPrefix(tuple, forbidden) {
								t.Errorf("controller ClusterRole unexpectedly grants forbidden permission: %s", tuple)
							}
						}
						if !connections {
							for _, forbidden := range connectionsForbiddenPrefixes {
								if strings.HasPrefix(tuple, forbidden) {
									t.Errorf("connections=false ClusterRole unexpectedly grants %s", tuple)
								}
							}
						}
					}
					if main.Namespace != "" {
						t.Errorf("ClusterRole has namespace %q", main.Namespace)
					}
					election := names.role + "-leader-election"
					role := &rbacv1.Role{}
					decodeStrict(t, docs, "Role", election, role)
					assertRules(t, role.Rules, electionRules())
					if len(permissionTuples(t, role.Rules)) != 3 {
						t.Errorf("got %d leader-election Role tuples, want 3", len(permissionTuples(t, role.Rules)))
					}
					if role.Namespace != names.ns {
						t.Errorf("Lease Role namespace=%q, want %q", role.Namespace, names.ns)
					}
					binding := &rbacv1.RoleBinding{}
					decodeStrict(t, docs, "RoleBinding", election, binding)
					if binding.Namespace != names.ns {
						t.Errorf("Lease binding namespace=%q, want %q", binding.Namespace, names.ns)
					}
					assertBinding(t, binding.RoleRef, binding.Subjects, "Role", election, names.sa, names.ns)
					configRoleName := names.role + "-config"
					cfgRole := &rbacv1.Role{}
					decodeStrict(t, docs, "Role", configRoleName, cfgRole)
					assertRules(t, cfgRole.Rules, configRules())
					if len(permissionTuples(t, cfgRole.Rules)) != 3 {
						t.Errorf("got %d config Role tuples, want 3", len(permissionTuples(t, cfgRole.Rules)))
					}
					if cfgRole.Namespace != names.ns {
						t.Errorf("Config Role namespace=%q, want %q", cfgRole.Namespace, names.ns)
					}
					cfgBinding := &rbacv1.RoleBinding{}
					decodeStrict(t, docs, "RoleBinding", configRoleName, cfgBinding)
					if cfgBinding.Namespace != names.ns {
						t.Errorf("Config binding namespace=%q, want %q", cfgBinding.Namespace, names.ns)
					}
					assertBinding(t, cfgBinding.RoleRef, cfgBinding.Subjects, "Role", configRoleName, names.sa, names.ns)
					for _, obj := range []struct{ labels, annotations map[string]string }{
						{role.Labels, role.Annotations}, {binding.Labels, binding.Annotations},
						{cfgRole.Labels, cfgRole.Annotations}, {cfgBinding.Labels, cfgBinding.Annotations},
					} {
						if !maps.Equal(obj.labels, main.Labels) || !maps.Equal(obj.annotations, main.Annotations) {
							t.Errorf("namespaced RBAC metadata not propagated: %+v", obj)
						}
					}
					clusterBinding := &rbacv1.ClusterRoleBinding{}
					bindingName := names.sa + "-" + names.role + "-binding"
					decodeStrict(t, docs, "ClusterRoleBinding", bindingName, clusterBinding)
					assertBinding(t, clusterBinding.RoleRef, clusterBinding.Subjects, "ClusterRole", names.role, names.sa, names.ns)
					sa := &corev1.ServiceAccount{}
					decodeStrict(t, docs, "ServiceAccount", names.sa, sa)
					if sa.Namespace != names.ns || deploymentOf(t, docs).Spec.Template.Spec.ServiceAccountName != names.sa {
						t.Error("deployment and RBAC ServiceAccounts differ")
					}
					assertRBACObjects(t, docs, []string{"ServiceAccount/" + names.sa, "ClusterRole/" + names.role,
						"ClusterRoleBinding/" + bindingName,
						"Role/" + election, "RoleBinding/" + election,
						"Role/" + configRoleName, "RoleBinding/" + configRoleName})
				})
			}
		}
	}
	t.Run("disabled", func(t *testing.T) {
		docs := renderChart(t, "kubocd-ctrl", func(v map[string]interface{}) {
			v["controller"].(map[string]interface{})["enabled"] = false
		})
		assertRBACObjects(t, docs, nil)
	})
}

func TestControllerChartMetricsRBAC(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		for _, secured := range []bool{false, true} {
			t.Run(fmt.Sprintf("enabled=%t/secured=%t", enabled, secured), func(t *testing.T) {
				docs := renderChart(t, "kubocd-ctrl", func(v map[string]interface{}) {
					m := v["controller"].(map[string]interface{})["metrics"].(map[string]interface{})
					m["enabled"], m["secured"] = enabled, secured
				})
				base := "kubocd-ctrl-controller"
				names := []string{"ServiceAccount/" + base, "ClusterRole/" + base,
					"ClusterRoleBinding/" + base + "-" + base + "-binding",
					"Role/" + base + "-leader-election", "RoleBinding/" + base + "-leader-election",
					"Role/" + base + "-config", "RoleBinding/" + base + "-config"}
				if enabled && secured {
					auth, reader := &rbacv1.ClusterRole{}, &rbacv1.ClusterRole{}
					decodeStrict(t, docs, "ClusterRole", base+"-metrics-auth", auth)
					decodeStrict(t, docs, "ClusterRole", base+"-metrics-reader", reader)
					assertRules(t, auth.Rules, []rbacv1.PolicyRule{rbacRule("authentication.k8s.io", "tokenreviews", "create"),
						rbacRule("authorization.k8s.io", "subjectaccessreviews", "create")})
					assertRules(t, reader.Rules, []rbacv1.PolicyRule{{NonResourceURLs: []string{"/metrics"}, Verbs: []string{"get"}}})
					b := &rbacv1.ClusterRoleBinding{}
					decodeStrict(t, docs, "ClusterRoleBinding", base+"-"+base+"-metrics-auth", b)
					assertBinding(t, b.RoleRef, b.Subjects, "ClusterRole", base+"-metrics-auth", base, "kubocd")
					names = append(names, "ClusterRole/"+base+"-metrics-auth", "ClusterRole/"+base+"-metrics-reader",
						"ClusterRoleBinding/"+base+"-"+base+"-metrics-auth")
				}
				main := &rbacv1.ClusterRole{}
				decodeStrict(t, docs, "ClusterRole", base, main)
				assertRules(t, main.Rules, controllerRules(false))
				assertRBACObjects(t, docs, names)
			})
		}
	}
}
