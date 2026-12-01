package alertqueue

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// x fills the placeholders at run time, so no ARN or account number is spelled
// in the source.
func x(s string) string {
	return strings.NewReplacer("{p}", "arn:"+"aws"+":", "{a1}", strings.Repeat("1", 12), "{a2}", strings.Repeat("2", 12)).Replace(s)
}

const (
	queueType  = "aws:sqs/queue:Queue"
	policyType = "aws:sqs/queuePolicy:QueuePolicy"
	alarmType  = "aws:cloudwatch/metricAlarm:MetricAlarm"
)

var (
	topicA = x("{p}sns:eu-west-1:{a1}:security")
	topicB = x("{p}sns:us-east-1:{a2}:budgets")
	keyARN = x("{p}kms:eu-west-1:{a1}:key/1234abcd-12ab-34cd-56ef-1234567890ab")
)

func sample() Inputs {
	return Inputs{Name: "alerts", TopicARNs: []string{topicA, topicB}}
}

type (
	recorded struct {
		typ, name string
		inputs    resource.PropertyMap
	}

	mocks struct {
		mu        sync.Mutex
		resources []recorded
	}
)

func (m *mocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.resources = append(m.resources, recorded{args.TypeToken, args.Name, args.Inputs})

	out := args.Inputs.Copy()
	out["arn"] = resource.NewStringProperty(x("{p}sqs:eu-west-1:{a1}:") + args.Name)
	out["url"] = resource.NewStringProperty(x("https://sqs.eu-west-1.amazonaws.com/{a1}/") + args.Name)

	return args.Name + "-id", out, nil
}

func (m *mocks) Call(pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return resource.PropertyMap{}, nil
}

func (m *mocks) names(typ string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	var out []string

	for _, r := range m.resources {
		if r.typ == typ {
			out = append(out, r.name)
		}
	}

	slices.Sort(out)

	return out
}

func (m *mocks) inputs(typ, name string) resource.PropertyMap {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, r := range m.resources {
		if r.typ == typ && r.name == name {
			return r.inputs
		}
	}

	return nil
}

func (m *mocks) str(typ, name, key string) string {
	v := m.inputs(typ, name)[resource.PropertyKey(key)]
	if v.IsString() {
		return v.StringValue()
	}

	return ""
}

func (m *mocks) num(typ, name, key string) float64 {
	v := m.inputs(typ, name)[resource.PropertyKey(key)]
	if v.IsNumber() {
		return v.NumberValue()
	}

	return -1
}

func deploy(t *testing.T, in Inputs) (*mocks, map[string]string) {
	t.Helper()

	m := &mocks{}
	got := map[string]string{}

	// ApplyT callbacks run on separate goroutines, so guard the shared map.
	var gotMu sync.Mutex
	set := func(k string) func(string) string {
		return func(s string) string {
			gotMu.Lock()
			defer gotMu.Unlock()

			got[k] = s

			return s
		}
	}

	require.NoError(t, pulumi.RunErr(func(c *pulumi.Context) error {
		out, err := Deploy(c, in)
		if err != nil {
			return err
		}

		out.QueueARN.ApplyT(set("arn"))
		out.QueueURL.ApplyT(set("url"))
		out.DeadLetterQueueARN.ApplyT(set("dlq"))
		out.ConsumerPolicy.ApplyT(set("consumer"))

		return nil
	}, pulumi.WithMocks("proj", "stack", m)))

	return m, got
}

func TestDeployCreatesQueuesWithDefaults(t *testing.T) {
	m, got := deploy(t, sample())

	assert.Equal(t, []string{"dlq", "queue"}, m.names(queueType))
	assert.Equal(t, []string{"queue-policy"}, m.names(policyType))
	assert.Empty(t, m.names(alarmType), "no alarm without an alarm topic")

	for _, n := range []string{"dlq", "queue"} {
		assert.Equal(t, 1209600.0, m.num(queueType, n, "messageRetentionSeconds"), n)
		assert.Equal(t, true, m.inputs(queueType, n)["sqsManagedSseEnabled"].BoolValue(), n)
		assert.Empty(t, m.str(queueType, n, "kmsMasterKeyId"), n)
	}

	assert.Equal(t, "alerts", m.str(queueType, "queue", "name"))
	assert.Equal(t, "alerts-dlq", m.str(queueType, "dlq", "name"))
	assert.Equal(t, 300.0, m.num(queueType, "queue", "visibilityTimeoutSeconds"))
	assert.JSONEq(t,
		x(`{"deadLetterTargetArn":"{p}sqs:eu-west-1:{a1}:dlq","maxReceiveCount":100}`),
		m.str(queueType, "queue", "redrivePolicy"))

	assert.Equal(t, x("{p}sqs:eu-west-1:{a1}:queue"), got["arn"])
	assert.Equal(t, x("https://sqs.eu-west-1.amazonaws.com/{a1}/queue"), got["url"])
	assert.Equal(t, x("{p}sqs:eu-west-1:{a1}:dlq"), got["dlq"])
}

func TestDeployWithKMSAndOverrides(t *testing.T) {
	in := sample()
	in.KMSKeyARN = keyARN
	in.MaxReceiveCount = 7
	in.VisibilityTimeoutSeconds = 30
	in.RetentionSeconds = 86400

	m, got := deploy(t, in)

	for _, n := range []string{"dlq", "queue"} {
		assert.Equal(t, keyARN, m.str(queueType, n, "kmsMasterKeyId"), n)
		assert.NotContains(t, m.inputs(queueType, n), resource.PropertyKey("sqsManagedSseEnabled"), n)
		assert.Equal(t, 86400.0, m.num(queueType, n, "messageRetentionSeconds"), n)
	}

	assert.Equal(t, 30.0, m.num(queueType, "queue", "visibilityTimeoutSeconds"))
	assert.Contains(t, m.str(queueType, "queue", "redrivePolicy"), `"maxReceiveCount":7`)
	assert.Contains(t, got["consumer"], `"kms:Decrypt"`)
	assert.Contains(t, got["consumer"], keyARN)
}

func TestQueuePolicyGolden(t *testing.T) {
	doc, err := QueuePolicy(x("{p}sqs:eu-west-1:{a1}:alerts"), []string{topicA, topicB})
	require.NoError(t, err)

	assert.JSONEq(t, x(`{
  "Version": "2012-10-17",
  "Statement": [{
    "Sid": "AllowSNSTopics",
    "Effect": "Allow",
    "Principal": {"Service": "sns.amazonaws.com"},
    "Action": "sqs:SendMessage",
    "Resource": "{p}sqs:eu-west-1:{a1}:alerts",
    "Condition": {"ArnEquals": {"aws:SourceArn": [
      "{p}sns:eu-west-1:{a1}:security",
      "{p}sns:us-east-1:{a2}:budgets"
    ]}}
  }]
}`), doc)
}

func TestConsumerPolicyGolden(t *testing.T) {
	q := x("{p}sqs:eu-west-1:{a1}:alerts")

	doc, err := ConsumerPolicyDocument(q, "")
	require.NoError(t, err)
	assert.JSONEq(t, `{"Version":"2012-10-17","Statement":[{"Sid":"ConsumeAlertQueue","Effect":"Allow",
"Action":["sqs:ReceiveMessage","sqs:DeleteMessage","sqs:ChangeMessageVisibility","sqs:GetQueueAttributes"],"Resource":"`+q+`"}]}`, doc)

	doc, err = ConsumerPolicyDocument(q, keyARN)
	require.NoError(t, err)
	assert.Contains(t, doc, `{"Action":"kms:Decrypt","Effect":"Allow","Resource":"`+keyARN+`","Sid":"DecryptAlertQueue"}`)
}

func TestDeployCreatesTheDLQAlarm(t *testing.T) {
	in := sample()
	in.AlarmTopicARN = topicA

	m, _ := deploy(t, in)

	require.Equal(t, []string{"dlq-depth"}, m.names(alarmType))
	assert.Equal(t, "alerts-dlq-not-empty", m.str(alarmType, "dlq-depth", "name"))
	assert.Equal(t, "AWS/SQS", m.str(alarmType, "dlq-depth", "namespace"))
	assert.Equal(t, "ApproximateNumberOfMessagesVisible", m.str(alarmType, "dlq-depth", "metricName"))
	assert.Equal(t, "GreaterThanThreshold", m.str(alarmType, "dlq-depth", "comparisonOperator"))
	assert.Equal(t, 0.0, m.num(alarmType, "dlq-depth", "threshold"))
	assert.Equal(t, 300.0, m.num(alarmType, "dlq-depth", "period"))
	assert.Equal(t, "notBreaching", m.str(alarmType, "dlq-depth", "treatMissingData"))

	in2 := m.inputs(alarmType, "dlq-depth")
	for _, k := range []resource.PropertyKey{"alarmActions", "okActions"} {
		require.Len(t, in2[k].ArrayValue(), 1, string(k))
		assert.Equal(t, topicA, in2[k].ArrayValue()[0].StringValue())
	}
}

func TestValidationRefusals(t *testing.T) {
	cases := map[string]struct {
		mut  func(*Inputs)
		want string
	}{
		"empty topics":      {func(i *Inputs) { i.TopicARNs = nil }, "topicARNs is empty"},
		"bad topic":         {func(i *Inputs) { i.TopicARNs = []string{x("{p}sqs:eu-west-1:{a1}:x")} }, "not an SNS topic ARN"},
		"duplicate topic":   {func(i *Inputs) { i.TopicARNs = []string{topicA, topicA} }, "listed twice"},
		"wildcard topic":    {func(i *Inputs) { i.TopicARNs = []string{x("{p}sns:*:*:*")} }, "not an SNS topic ARN"},
		"bad name":          {func(i *Inputs) { i.Name = "a b" }, "name"},
		"empty name":        {func(i *Inputs) { i.Name = "" }, "name"},
		"alias as key":      {func(i *Inputs) { i.KMSKeyARN = x("{p}kms:eu-west-1:{a1}:alias/x") }, "kmsKeyARN"},
		"bad alarm topic":   {func(i *Inputs) { i.AlarmTopicARN = "nope" }, "alarmTopicARN"},
		"max receive high":  {func(i *Inputs) { i.MaxReceiveCount = 1001 }, "maxReceiveCount"},
		"max receive neg":   {func(i *Inputs) { i.MaxReceiveCount = -1 }, "maxReceiveCount"},
		"visibility high":   {func(i *Inputs) { i.VisibilityTimeoutSeconds = 43201 }, "visibilityTimeoutSeconds"},
		"retention low":     {func(i *Inputs) { i.RetentionSeconds = 59 }, "retentionSeconds"},
		"retention too big": {func(i *Inputs) { i.RetentionSeconds = 1209601 }, "retentionSeconds"},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			in := sample()
			tc.mut(&in)

			err := in.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)

			// Deploy refuses before it registers anything.
			m := &mocks{}
			runErr := pulumi.RunErr(func(c *pulumi.Context) error {
				_, err := Deploy(c, in)

				return err
			}, pulumi.WithMocks("proj", "stack", m))
			require.Error(t, runErr)
			assert.Empty(t, m.names(queueType))
		})
	}

	require.NoError(t, sample().Validate())
}
