package test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"

	g "github.com/onsi/ginkgo/v2"

	configv1 "github.com/openshift/api/config/v1"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/wait"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// The AWS cloud controller manager (CCM) gives each ingress rule that it adds
// to the cluster nodes' security groups for an NLB one of these descriptions.
// The client and health check rule descriptions have the suffix "=<NLB name>".
// See NLBClientRuleDescription, NLBHealthCheckRuleDescription, and
// NLBMtuDiscoveryRuleDescription in
// <https://github.com/openshift/cloud-provider-aws/blob/main/pkg/providers/v1/aws.go>.
const (
	nlbClientRuleDescription       = "kubernetes.io/rule/nlb/client"
	nlbHealthCheckRuleDescription  = "kubernetes.io/rule/nlb/health"
	nlbMTUDiscoveryRuleDescription = "kubernetes.io/rule/nlb/mtu"
)

// getRegion fetches the AWS region from the infrastructure config.
func getRegion(infra *configv1.Infrastructure) (string, error) {
	if infra.Status.PlatformStatus != nil && infra.Status.PlatformStatus.AWS != nil && len(infra.Status.PlatformStatus.AWS.Region) != 0 {
		return infra.Status.PlatformStatus.AWS.Region, nil
	}
	return "", fmt.Errorf("region not found")
}

// loadAWSConfig loads the cluster's AWS region and credentials. The root
// credentials secret is preferred when present. Hosted clusters do not expose
// that secret, so use the SDK's default credential chain in that case.
func (c *clients) loadAWSConfig(ctx context.Context, infra *configv1.Infrastructure) (aws.Config, error) {
	region, err := getRegion(infra)
	if err != nil {
		return aws.Config{}, err
	}

	loadOptions := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(region)}
	secret := &corev1.Secret{}
	if err := c.client.Get(ctx, crclient.ObjectKey{Namespace: "kube-system", Name: "aws-creds"}, secret); err != nil {
		if !apierrors.IsNotFound(err) {
			return aws.Config{}, fmt.Errorf("failed to get aws-creds secret: %w", err)
		}
	} else {
		accessKeyID := string(secret.Data["aws_access_key_id"])
		secretAccessKey := string(secret.Data["aws_secret_access_key"])
		if accessKeyID == "" || secretAccessKey == "" {
			return aws.Config{}, fmt.Errorf("aws-creds secret is missing required key(s)")
		}
		loadOptions = append(loadOptions, awsconfig.WithCredentialsProvider(
			awscreds.NewStaticCredentialsProvider(accessKeyID, secretAccessKey, ""),
		))
	}

	cfg, err := awsconfig.LoadDefaultConfig(ctx, loadOptions...)
	if err != nil {
		return aws.Config{}, fmt.Errorf("failed to load AWS config: %w", err)
	}
	return cfg, nil
}

// createEC2Client creates an EC2 client using the cluster's AWS configuration.
func (c *clients) createEC2Client(ctx context.Context, infra *configv1.Infrastructure) (*ec2.Client, error) {
	cfg, err := c.loadAWSConfig(ctx, infra)
	if err != nil {
		return nil, err
	}
	return ec2.NewFromConfig(cfg), nil
}

// getVPCID returns the VPC ID of the cluster by looking up the EC2 instance
// backing a cluster node.  Unlike a "kubernetes.io/cluster/<infraID>: owned"
// tag lookup, this works for installer-created VPCs as well as for BYO or
// shared VPCs (for example, proxy, shared-VPC, and UPI installs), which carry
// no cluster tag.
func (c *clients) getVPCID(ctx context.Context, ec2Client *ec2.Client) (string, error) {
	nodes := &corev1.NodeList{}
	if err := c.client.List(ctx, nodes); err != nil {
		return "", fmt.Errorf("failed to list nodes: %w", err)
	}
	for _, node := range nodes.Items {
		// The provider ID has the format aws:///<availability-zone>/<instance-id>.
		providerID := node.Spec.ProviderID
		if !strings.HasPrefix(providerID, "aws://") {
			continue
		}
		instanceID := providerID[strings.LastIndex(providerID, "/")+1:]
		if !strings.HasPrefix(instanceID, "i-") {
			continue
		}
		out, err := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{instanceID},
		})
		if err != nil {
			return "", fmt.Errorf("failed to describe instance %s for node %s: %w", instanceID, node.Name, err)
		}
		for _, reservation := range out.Reservations {
			for _, instance := range reservation.Instances {
				if vpcID := aws.ToString(instance.VpcId); len(vpcID) != 0 {
					return vpcID, nil
				}
			}
		}
	}
	return "", fmt.Errorf("failed to determine VPC ID from the EC2 instance of any of %d nodes", len(nodes.Items))
}

// createSecurityGroup creates a security group in the given VPC allowing inbound HTTP/HTTPS so the NLB can function.
func createSecurityGroup(ctx context.Context, ec2Client *ec2.Client, clusterName, vpcID string) (string, error) {
	groupName := fmt.Sprintf("%s-ote-sg-%s", clusterName, rand.String(5))
	result, err := ec2Client.CreateSecurityGroup(ctx, &ec2.CreateSecurityGroupInput{
		GroupName:   aws.String(groupName),
		Description: aws.String("OTE test security group for NLB ingress controller"),
		VpcId:       aws.String(vpcID),
		TagSpecifications: []ec2types.TagSpecification{
			{
				ResourceType: ec2types.ResourceTypeSecurityGroup,
				Tags: []ec2types.Tag{
					{Key: aws.String("Name"), Value: aws.String(groupName)},
					{Key: aws.String("kubernetes.io/cluster/" + clusterName), Value: aws.String("owned")},
				},
			},
		},
	})
	if err != nil {
		return "", fmt.Errorf("failed to create security group: %w", err)
	}
	sgID := aws.ToString(result.GroupId)

	if _, err := ec2Client.AuthorizeSecurityGroupIngress(ctx, &ec2.AuthorizeSecurityGroupIngressInput{
		GroupId: aws.String(sgID),
		IpPermissions: []ec2types.IpPermission{
			{
				IpProtocol: aws.String("tcp"),
				FromPort:   aws.Int32(80),
				ToPort:     aws.Int32(80),
				IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("0.0.0.0/0"), Description: aws.String("Allow inbound HTTP traffic for OTE test")}},
			},
			{
				IpProtocol: aws.String("tcp"),
				FromPort:   aws.Int32(443),
				ToPort:     aws.Int32(443),
				IpRanges:   []ec2types.IpRange{{CidrIp: aws.String("0.0.0.0/0"), Description: aws.String("Allow inbound HTTPS traffic for OTE test")}},
			},
		},
	}); err != nil {
		return "", fmt.Errorf("failed to authorize security group ingress: %w", err)
	}
	return sgID, nil
}

// deleteSecurityGroup deletes the security group, treating a missing group as success and
// retrying transient errors (e.g. the SG is still attached to the NLB ENI) until the timeout.
func deleteSecurityGroup(ctx context.Context, ec2Client *ec2.Client, sgID string, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 15*time.Second, timeout, true, func(ctx context.Context) (bool, error) {
		_, err := ec2Client.DeleteSecurityGroup(ctx, &ec2.DeleteSecurityGroupInput{GroupId: aws.String(sgID)})
		if err != nil {
			if isAWSErrorCode(err, "InvalidGroup.NotFound") {
				return true, nil
			}
			// Retry transient errors such as DependencyViolation while the NLB is torn down.
			return false, nil
		}
		return true, nil
	})
}

// nlbName returns the name of the NLB that the CCM provisions for the given
// Service.  It mirrors cloudprovider.DefaultLoadBalancerName from
// k8s.io/cloud-provider, which the CCM uses and which is not vendored here.
func nlbName(svc *corev1.Service) string {
	name := "a" + strings.ReplaceAll(string(svc.UID), "-", "")
	if len(name) > 32 {
		name = name[:32]
	}
	return name
}

// appendNLBName appends the name of the NLB for the named IngressController's
// current LoadBalancer Service to names and returns the extended slice.  The
// NLB name is derived from the Service's UID, so it must be recorded for every
// Service that a test causes to be created, including a Service that replaces
// an earlier one.  Because the name is only used for best-effort cleanup, a
// failure to get the Service is logged rather than returned.
func (c *clients) appendNLBName(ctx context.Context, names []string, icName string) []string {
	svc := &corev1.Service{}
	if err := c.client.Get(ctx, lbServiceName(icName), svc); err != nil {
		g.GinkgoWriter.Printf("Failed to get the LoadBalancer service for ingresscontroller %s to record its NLB name: %v\n", icName, err)
		return names
	}
	return append(names, nlbName(svc))
}

// getNodeSecurityGroupIDs returns the IDs of the security groups of the EC2
// instances that back the cluster nodes.
func (c *clients) getNodeSecurityGroupIDs(ctx context.Context, ec2Client *ec2.Client) ([]string, error) {
	nodes := &corev1.NodeList{}
	if err := c.client.List(ctx, nodes); err != nil {
		return nil, fmt.Errorf("failed to list nodes: %w", err)
	}
	sgIDs := sets.New[string]()
	for _, node := range nodes.Items {
		// The provider ID has the format aws:///<availability-zone>/<instance-id>.
		providerID := node.Spec.ProviderID
		if !strings.HasPrefix(providerID, "aws://") {
			continue
		}
		instanceID := providerID[strings.LastIndex(providerID, "/")+1:]
		if !strings.HasPrefix(instanceID, "i-") {
			continue
		}
		out, err := ec2Client.DescribeInstances(ctx, &ec2.DescribeInstancesInput{
			InstanceIds: []string{instanceID},
		})
		if err != nil {
			return nil, fmt.Errorf("failed to describe instance %s for node %s: %w", instanceID, node.Name, err)
		}
		for _, reservation := range out.Reservations {
			for _, instance := range reservation.Instances {
				for _, sg := range instance.SecurityGroups {
					if sgID := aws.ToString(sg.GroupId); len(sgID) != 0 {
						sgIDs.Insert(sgID)
					}
				}
			}
		}
	}
	return sets.List(sgIDs), nil
}

// revokeNLBNodeSecurityGroupRules revokes the ingress rules that the CCM added
// to the cluster nodes' security groups for the NLBs with the given names.
//
// This is a workaround for OCPBUGS-161014: when the CCM deletes an NLB, it
// removes these rules only from security groups that are tagged with
// "kubernetes.io/cluster/<infraID>".  The node security groups of UPI clusters
// are not tagged, so every NLB that a test creates leaks rules until the
// security groups reach their rule limit and no more load balancers can be
// provisioned.  Remove this workaround once the CCM is fixed.
//
// Call this only after the NLBs' Services are gone so that the CCM is done
// with them.  Only the client and health check rules for the given NLBs are
// revoked, along with the shared MTU discovery rule if, as in the CCM, no
// client rule remains in the security group.  Rules or security groups that
// are already gone are not treated as errors.  Errors are aggregated so that a
// failure for one security group does not prevent cleaning up the others.
func (c *clients) revokeNLBNodeSecurityGroupRules(ctx context.Context, ec2Client *ec2.Client, lbNames []string) error {
	if len(lbNames) == 0 {
		return nil
	}
	descriptions := sets.New[string]()
	for _, name := range lbNames {
		descriptions.Insert(nlbClientRuleDescription+"="+name, nlbHealthCheckRuleDescription+"="+name)
	}

	sgIDs, err := c.getNodeSecurityGroupIDs(ctx, ec2Client)
	if err != nil {
		return err
	}
	if len(sgIDs) == 0 {
		return fmt.Errorf("failed to find the security groups of any node")
	}

	var errs []error
	for _, sgID := range sgIDs {
		// Describe each group separately so that a group that is already
		// gone does not prevent cleaning up the others.
		out, err := ec2Client.DescribeSecurityGroups(ctx, &ec2.DescribeSecurityGroupsInput{GroupIds: []string{sgID}})
		if err != nil {
			if isAWSErrorCode(err, "InvalidGroup.NotFound") {
				g.GinkgoWriter.Printf("Security group %s is already gone\n", sgID)
				continue
			}
			errs = append(errs, fmt.Errorf("failed to describe security group %s: %w", sgID, err))
			continue
		}
		for _, sg := range out.SecurityGroups {
			if err := revokeNLBRules(ctx, ec2Client, sg, descriptions); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return utilerrors.NewAggregate(errs)
}

// revokeNLBRules revokes the ingress rules with the given descriptions from the
// security group, followed by the MTU discovery rule if no client rule remains.
func revokeNLBRules(ctx context.Context, ec2Client *ec2.Client, sg ec2types.SecurityGroup, descriptions sets.Set[string]) error {
	sgID := aws.ToString(sg.GroupId)
	nlbRules := filterIPPermissions(sg.IpPermissions, descriptions.Has)
	if len(nlbRules) == 0 {
		return nil
	}
	if err := revokeSecurityGroupIngress(ctx, ec2Client, sgID, nlbRules); err != nil {
		return err
	}
	// The CCM keeps the MTU discovery rule while any client rule remains; it
	// matches client rules by substring.
	otherClientRules := filterIPPermissions(sg.IpPermissions, func(description string) bool {
		return strings.Contains(description, nlbClientRuleDescription) && !descriptions.Has(description)
	})
	if len(otherClientRules) != 0 {
		return nil
	}
	mtuRules := filterIPPermissions(sg.IpPermissions, func(description string) bool {
		return description == nlbMTUDiscoveryRuleDescription
	})
	return revokeSecurityGroupIngress(ctx, ec2Client, sgID, mtuRules)
}

// filterIPPermissions returns a permission for each IP range in perms whose
// description satisfies match.  Each returned permission has just that one
// range so that revoking it leaves the permission's other ranges intact.
func filterIPPermissions(perms []ec2types.IpPermission, match func(description string) bool) []ec2types.IpPermission {
	var filtered []ec2types.IpPermission
	for _, perm := range perms {
		for _, ipRange := range perm.IpRanges {
			if match(aws.ToString(ipRange.Description)) {
				filtered = append(filtered, ec2types.IpPermission{
					IpProtocol: perm.IpProtocol,
					FromPort:   perm.FromPort,
					ToPort:     perm.ToPort,
					IpRanges:   []ec2types.IpRange{ipRange},
				})
			}
		}
		for _, ipv6Range := range perm.Ipv6Ranges {
			if match(aws.ToString(ipv6Range.Description)) {
				filtered = append(filtered, ec2types.IpPermission{
					IpProtocol: perm.IpProtocol,
					FromPort:   perm.FromPort,
					ToPort:     perm.ToPort,
					Ipv6Ranges: []ec2types.Ipv6Range{ipv6Range},
				})
			}
		}
	}
	return filtered
}

// revokeSecurityGroupIngress revokes the given ingress rules, each with a single
// IP range, from the security group and logs them.  Rules or a security group
// that are already gone are not treated as errors.
func revokeSecurityGroupIngress(ctx context.Context, ec2Client *ec2.Client, sgID string, rules []ec2types.IpPermission) error {
	if len(rules) == 0 {
		return nil
	}
	out, err := ec2Client.RevokeSecurityGroupIngress(ctx, &ec2.RevokeSecurityGroupIngressInput{
		GroupId:       aws.String(sgID),
		IpPermissions: rules,
	})
	if err != nil {
		switch {
		case isAWSErrorCode(err, "InvalidGroup.NotFound"):
			g.GinkgoWriter.Printf("Security group %s is already gone\n", sgID)
			return nil
		case isAWSErrorCode(err, "InvalidPermission.NotFound") && len(rules) > 1:
			// If any rule in the request is missing, EC2 revokes none
			// of them, so revoke the rules one at a time.
			var errs []error
			for _, rule := range rules {
				if err := revokeSecurityGroupIngress(ctx, ec2Client, sgID, []ec2types.IpPermission{rule}); err != nil {
					errs = append(errs, err)
				}
			}
			return utilerrors.NewAggregate(errs)
		case isAWSErrorCode(err, "InvalidPermission.NotFound"):
			g.GinkgoWriter.Printf("Ingress rule in security group %s is already gone: %s\n", sgID, formatIPPermission(rules[0]))
			return nil
		default:
			return fmt.Errorf("failed to revoke ingress rules from security group %s: %w", sgID, err)
		}
	}
	for _, rule := range rules {
		g.GinkgoWriter.Printf("Revoked ingress rule from security group %s: %s\n", sgID, formatIPPermission(rule))
	}
	if len(out.UnknownIpPermissions) != 0 {
		g.GinkgoWriter.Printf("%d of the ingress rules were not found in security group %s\n", len(out.UnknownIpPermissions), sgID)
	}
	return nil
}

// formatIPPermission formats an ingress rule with a single IP range for logging.
func formatIPPermission(rule ec2types.IpPermission) string {
	var cidr, description string
	if len(rule.IpRanges) != 0 {
		cidr, description = aws.ToString(rule.IpRanges[0].CidrIp), aws.ToString(rule.IpRanges[0].Description)
	} else if len(rule.Ipv6Ranges) != 0 {
		cidr, description = aws.ToString(rule.Ipv6Ranges[0].CidrIpv6), aws.ToString(rule.Ipv6Ranges[0].Description)
	}
	return fmt.Sprintf("%s ports %d-%d from %s (%q)", aws.ToString(rule.IpProtocol), aws.ToInt32(rule.FromPort), aws.ToInt32(rule.ToPort), cidr, description)
}

// isAWSErrorCode reports whether err is (or wraps) a smithy API error with the given code.
func isAWSErrorCode(err error, code string) bool {
	var apiErr interface{ ErrorCode() string }
	if errors.As(err, &apiErr) {
		return apiErr.ErrorCode() == code
	}
	return false
}

// NewEC2Client builds an EC2 client for use by extension test packages.
func NewEC2Client(ctx context.Context) (*ec2.Client, error) {
	c, err := newClients()
	if err != nil {
		return nil, err
	}
	infra, err := c.getInfrastructure(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get infrastructure config: %w", err)
	}
	client, err := c.createEC2Client(ctx, infra)
	if err != nil {
		return nil, fmt.Errorf("failed to create EC2 client: %w", err)
	}
	return client, nil
}
