package aws

// The lists' sizes fill the lab's security group, so CloudFormation cannot
// replace one of its rules there: it creates the new rule before it deletes
// the old one, and a full group refuses it. A port change has to replace the
// whole group instead, and it does when the group's description, a
// replacement property, names every port its rules open. This test holds
// each group's description to its rules, so a new port cannot be added
// without it.

import (
	"fmt"
	"os"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestSecurityGroupDescriptionsNameTheirPorts(t *testing.T) {
	raw, err := os.ReadFile("fintechlab.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	resources := get(doc.Content[0], "Resources")
	if resources == nil {
		t.Fatal("fintechlab.yaml has no Resources")
	}

	// Every group's description, and the ports its rules open: rules of
	// their own (AWS::EC2::SecurityGroupIngress) and rules inline.
	descriptions := map[string]string{}
	ports := map[string][]string{}
	for i := 0; i+1 < len(resources.Content); i += 2 {
		name, res := resources.Content[i].Value, resources.Content[i+1]
		props := get(res, "Properties")
		switch scalar(get(res, "Type")) {
		case "AWS::EC2::SecurityGroup":
			descriptions[name] = scalar(get(props, "GroupDescription"))
			if inline := get(props, "SecurityGroupIngress"); inline != nil {
				for _, rule := range inline.Content {
					ports[name] = append(ports[name], span(rule))
				}
			}
		case "AWS::EC2::SecurityGroupIngress":
			group := get(props, "GroupId")
			if group == nil || group.Tag != "!Ref" {
				t.Errorf("%s: GroupId is not a !Ref to a security group in the template", name)
				continue
			}
			ports[group.Value] = append(ports[group.Value], span(props))
		}
	}

	if len(ports) == 0 {
		t.Fatal("found no security group rules in fintechlab.yaml")
	}
	for group, spans := range ports {
		desc, ok := descriptions[group]
		if !ok {
			t.Errorf("rules name %s, which is not a security group in the template", group)
			continue
		}
		for _, s := range spans {
			if !regexp.MustCompile(`(^|[^0-9-])` + regexp.QuoteMeta(s) + `([^0-9-]|$)`).MatchString(desc) {
				t.Errorf("%s opens %s, which its GroupDescription (%q) does not name: name it, so the change replaces the group rather than a rule in a full one", group, s, desc)
			}
		}
	}
}

// span: a rule's ports as the description names them, 8080-8094 or 8097.
func span(rule *yaml.Node) string {
	from, to := scalar(get(rule, "FromPort")), scalar(get(rule, "ToPort"))
	if from == to {
		return from
	}
	return fmt.Sprintf("%s-%s", from, to)
}

// get: a mapping's value for key, nil when it has none.
func get(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalar(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	return n.Value
}
