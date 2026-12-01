package ec2

import (
	"fmt"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/truvity/asg"
	"github.com/truvity/asg/bootstrap"

	"github.com/pulumi/pulumi-aws/sdk/v7/go/aws/s3"
)

const (
	// hookHeartbeatSeconds is how long a lifecycle hook waits for the instance
	// to complete it before the launch is abandoned and replaced: a first boot
	// downloads three binaries on a nano.
	hookHeartbeatSeconds = 900

	// warmPoolMaxPrepared caps the prepared instances: the group's one plus the
	// one stopped instance waiting.
	warmPoolMaxPrepared = 2

	// sgDeleteTimeout bounds the provider's retry of DependencyViolation when
	// the replaced group is deleted. The old group is deleted at the end of the
	// update, while the instance refresh (about 8 minutes, the warm pool too)
	// is still terminating the instances that hold interfaces on it.
	sgDeleteTimeout = "30m"

	// privatePageDescription is the security group rule of a private page.
	privatePageDescription = "the private status page, from the peered network"
)

// Box is what NewEC2 creates. It is the appliance of github.com/truvity/asg,
// registered as the component "statusbox:ec2:Box", plus what
// belongs to the status box alone.
type Box struct {
	*asg.Appliance

	// Group (promoted from the appliance) is the Auto Scaling group: min = max
	// = desired = 1, two Availability Zones, a warm pool of one stopped
	// instance. LaunchTemplate carries the image, the user-data, IMDSv2 and the
	// root volume. Role and InstanceProfile are the instance's identity; its
	// policy is scoped to the parameters, the replica prefix, the group and the
	// key. SecurityGroup admits nothing in except PrivateIngressCIDRs on the
	// private instance's port, and SSH.IngressCIDRs on TCP 22 when SSH is set.

	// ConfigObjects are the S3 objects holding the rendered Gatus
	// configurations (and the extra CA bundle): content-addressed, in
	// <Bucket>/<BucketPrefix>/config/. The box fetches them at its first boot.
	ConfigObjects []*s3.BucketObjectv2

	// UserData is what the launch template carries: the composed cloud-config,
	// gzipped when it is large. It holds no secret. Its Objects (the setup
	// script) are uploaded by the box under the replica prefix too.
	UserData *bootstrap.Rendered
}

// privatePorts are the ports of the instances that are not Public.
func (a Args) privatePorts() []int {
	var ports []int

	for _, inst := range a.Instances {
		if !inst.Public {
			ports = append(ports, inst.Port)
		}
	}

	return ports
}

// NewEC2 creates the box. See the package comment and docs/statusbox.md.
//
// The user-data is applied at launch, so a change to anything it renders from
// (a Version, a Config, a parameter name, the Litestream pin, a module) is a new
// launch template version, which the group's instance refresh rolls out: the
// one instance is replaced and restores its databases from the replica.
//
// The resources are built by github.com/truvity/asg. The user-data is composed
// from the box's own module and the library's (watchdog, tunnel, ssh,
// self-registration), the role's policy is the one the library generates from
// it plus the box's replica statements, and the Compat options keep every
// logical name, type, parent and physical name the box had (see
// resourceset_test.go).
func NewEC2(ctx *pulumi.Context, name string, a *Args, opts ...pulumi.ResourceOption) (*Box, error) {
	if a == nil {
		return nil, fmt.Errorf("statusbox/ec2: NewEC2(%q, ...): args is nil", name)
	}

	if !nameRE.MatchString(name) {
		return nil, fmt.Errorf("statusbox/ec2: NewEC2(%q, ...): the name becomes the Auto Scaling group name and must match %s", name, nameRE)
	}

	if err := a.validate(); err != nil {
		return nil, fmt.Errorf("statusbox/ec2: NewEC2(%q, ...): %w", name, err)
	}

	gatusSHA, err := a.gatusChecksums()
	if err != nil {
		return nil, fmt.Errorf("statusbox/ec2: NewEC2(%q, ...): %w", name, err)
	}

	c, err := a.compose(name, gatusSHA)
	if err != nil {
		return nil, fmt.Errorf("statusbox/ec2: NewEC2(%q, ...): %w", name, err)
	}

	app, err := asg.New(ctx, name, a.applianceArgs(name, c), opts...)
	if err != nil {
		return nil, fmt.Errorf("statusbox/ec2: NewEC2(%q, ...): %w", name, err)
	}

	// The setup script is the plan's own object, listed before the Gatus
	// configurations, which are the appliance's Extra ones.
	return &Box{Appliance: app, ConfigObjects: app.Objects, UserData: c.Rendered}, nil
}

// applianceArgs maps the box onto the appliance library: the composed
// user-data, the generated policy plus the replica statements, and the Compat
// options that keep every name where it was.
func (a Args) applianceArgs(name string, c composed) *asg.Args {
	physical := namesFor(name)

	// The objects the user-data names by digest. The Gatus configurations are
	// the box's own, so they are Extra: the library uploads them and the role
	// reads them under the replica prefix. The setup script is the plan's.
	var (
		extra    []bootstrap.Object
		logical  = map[string]string{}
		tagNames = map[string]string{}
	)

	setup := setupObject()
	logical[setup.SHA256()] = name + "-" + setup.resourceSuffix()
	tagNames[setup.SHA256()] = name + "-" + setup.Name

	for _, o := range a.bucketObjects() {
		sum := o.SHA256()

		extra = append(extra, bootstrap.Object{Key: o.Key(a.BucketPrefix), SHA256: sum, Content: []byte(o.Content)})
		logical[sum] = name + "-" + o.resourceSuffix()
		tagNames[sum] = name + "-" + o.Name
	}

	yes := true
	maxPrepared := warmPoolMaxPrepared

	args := &asg.Args{
		Names:     asg.Names{Base: physical.asg, Role: physical.role, Hook: physical.hook},
		Partition: partition,
		Tags:      a.Tags,
		Provider:  a.Provider,
		UserData:  c.Rendered,
		Objects: asg.ObjectsArgs{
			Bucket:    a.Bucket,
			KMSKeyARN: a.KMSKeyARN,
			Extra:     extra,
			Tags: func(o bootstrap.Object) map[string]string {
				tags := map[string]string{"Name": tagNames[o.SHA256], "ManagedBy": "pulumi"}
				for k, v := range a.Tags {
					tags[k] = v
				}

				return tags
			},
		},
		Image: a.imageArgs(),
		Instance: asg.InstanceArgs{
			Type:       a.instanceType(),
			RootVolume: &asg.RootVolumeArgs{SizeGiB: a.rootVolumeGiB()},
			// A dynamic public IPv4 address, no Elastic IP and no NAT: the box
			// only dials out, and nothing is admitted in (see SecurityGroup).
			PublicIP: &yes,
		},
		Group:    asg.GroupArgs{SubnetIDs: a.SubnetIDs},
		Hook:     &asg.HookArgs{HeartbeatTimeoutSeconds: hookHeartbeatSeconds},
		WarmPool: &asg.WarmPoolArgs{MinSize: 1, MaxGroupPreparedCapacity: &maxPrepared},
		// With one instance, a refresh replaces it before launching the next:
		// the replica has exactly one writer at any time. No trigger: the API
		// starts the refresh on every launch template version change.
		Refresh: &asg.RefreshArgs{},
		IAM: asg.IAMArgs{
			PermissionsBoundary: a.PermissionsBoundary,
			PolicyName:          "statusbox",
		},
		Contribution: c.Contribution,
		Security: asg.SecurityArgs{
			VPCID:         a.VPCID,
			Description:   a.securityGroupDescription(),
			Ingress:       a.securityGroupIngress(),
			DeleteTimeout: sgDeleteTimeout,
		},
		Compat: asg.Compat{
			ComponentType:          "statusbox:ec2:Box",
			GroupTagsExcludeCommon: true,
			Names: asg.Logical{
				ManagedPolicy: func(int, string) string { return name + "-ssm-core" },
				Object:        func(o bootstrap.Object) string { return logical[o.SHA256] },
			},
		},
	}

	if a.SessionManager {
		args.IAM.ManagedPolicyARNs = []string{"arn:" + partition + ":iam::" + partition + ":policy/AmazonSSMManagedInstanceCore"}
	}

	return args
}

// imageArgs is the image the launch template runs: the pinned ID when
// Args.ImageID is set, otherwise the newest Amazon Linux 2023 image of the
// architecture, read from Amazon's public parameter on every run.
func (a Args) imageArgs() asg.ImageArgs {
	if a.ImageID != "" {
		return asg.ImageArgs{ID: pulumi.String(a.ImageID)}
	}

	return asg.ImageArgs{SSMParameter: a.architecture().ssmAMI}
}

// securityGroupDescription is the group's description. A description cannot
// change in place, so it moves only for a box that turns SSH on (that box's
// group is replaced, create first: see asg.Names.SecurityGroup).
func (a Args) securityGroupDescription() string {
	if len(a.sshCIDRs()) > 0 {
		return "statusbox: no inbound except the private page and SSH (opkssh) from the listed networks"
	}

	return "statusbox: no inbound except the private page from the listed networks"
}

// securityGroupIngress admits nothing in but PrivateIngressCIDRs to the private
// instances' ports. SSH's TCP 22 is the ssh module's own rule. Everything is let
// out (probes, S3, SSM, the tunnel).
func (a Args) securityGroupIngress() []asg.Rule {
	var rules []asg.Rule

	if len(a.PrivateIngressCIDRs) > 0 {
		for _, port := range a.privatePorts() {
			rules = append(rules, asg.Rule{
				Description: privatePageDescription,
				Protocol:    "tcp",
				FromPort:    port,
				ToPort:      port,
				CIDRs:       a.PrivateIngressCIDRs,
			})
		}
	}

	return rules
}
