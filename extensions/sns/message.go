package sns

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// The types of message SNS sends an HTTPS endpoint.
const (
	messageSubscribe    = "SubscriptionConfirmation"
	messageNotification = "Notification"
	messageUnsubscribe  = "UnsubscribeConfirmation"
)

// Message is what SNS POSTs to a subscribed endpoint.
type Message struct {
	Type      string
	MessageID string `json:"MessageId"`
	TopicARN  string `json:"TopicArn"`
	// Subject is nil when the publisher gave none: the signature covers it
	// only when it is there.
	Subject      *string
	Message      string
	Timestamp    string
	Token        string
	SubscribeURL string

	SignatureVersion string
	Signature        string
	SigningCertURL   string
}

var (
	// ErrMessage is a body that isn't an SNS message.
	ErrMessage = errors.New("not an SNS message")
	// ErrSignature is a message AWS did not sign, or one that names a host
	// other than SNS's to check it with.
	ErrSignature = errors.New("signature rejected")
	// ErrUnavailable is an SNS host that could not be reached or refused:
	// the message may be good, so SNS is asked to send it again.
	ErrUnavailable = errors.New("SNS unavailable")

	messageIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,100}$`)
	topicPattern     = regexp.MustCompile(`^arn:aws[a-z0-9-]*:sns:[a-z0-9-]+:[0-9]{12}:[A-Za-z0-9_.-]{1,256}$`)
	// urlPattern is an HTTPS URL at SNS's own endpoint in a region:
	// sns.<region> under the domain of a public AWS partition (the
	// commercial and GovCloud regions, China, the European Sovereign
	// Cloud). The label must have a region's shape, since other services'
	// names have the same form: an S3 bucket called "sns" is served at
	// sns.s3.amazonaws.com and sns.s3-us-west-2.amazonaws.com, and holds
	// what its owner likes. The slash right after the host leaves no room
	// for a user, a port or a longer name.
	urlPattern = regexp.MustCompile(`^https://sns\.[a-z]{2,}(-[a-z]+)+-[0-9]+\.amazonaws\.(com|com\.cn|eu)/`)
)

// ParseMessage reads a request's body as an SNS message. It has been
// checked for shape only: nothing in it may be trusted before Verify.
func ParseMessage(body []byte) (Message, error) {
	var m Message
	if json.Unmarshal(body, &m) != nil || !messageIDPattern.MatchString(m.MessageID) || !topicPattern.MatchString(m.TopicARN) {
		return Message{}, ErrMessage
	}
	switch m.Type {
	case messageSubscribe, messageNotification, messageUnsubscribe:
		return m, nil
	}
	return Message{}, ErrMessage
}

// signed is the text SNS signs: the message's signed fields in byte order,
// each as its name and value on lines of their own, with a newline after
// the last.
func (m Message) signed() string {
	fields := []string{"Message", m.Message, "MessageId", m.MessageID}
	if m.Type == messageNotification {
		if m.Subject != nil {
			fields = append(fields, "Subject", *m.Subject)
		}
		fields = append(fields, "Timestamp", m.Timestamp)
	} else {
		fields = append(fields, "SubscribeURL", m.SubscribeURL, "Timestamp", m.Timestamp, "Token", m.Token)
	}
	fields = append(fields, "TopicArn", m.TopicARN, "Type", m.Type)
	return strings.Join(fields, "\n") + "\n"
}

// snsURL parses an URL a message names and refuses any that isn't HTTPS to
// SNS itself. Both URLs a message names come from the request, so without
// this a sender could have the daemon call any address it can reach.
func snsURL(raw string) (*url.URL, error) {
	refused := fmt.Errorf("%w: it names an address that isn't an SNS host", ErrSignature)
	if !urlPattern.MatchString(raw) {
		return nil, refused
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, refused
	}
	return u, nil
}

const (
	// fetchTimeout bounds one request to SNS. SNS gives an endpoint about
	// 15 seconds to answer, and a confirmation takes two requests.
	fetchTimeout = 5 * time.Second
	// maxFetch bounds what is read of an answer.
	maxFetch = 64 << 10
	// maxCertificates bounds the certificates kept. SNS signs with one for
	// each region at a time.
	maxCertificates = 32
)

// Client makes the two requests a message can ask for: the certificate that
// signed it, and a subscription's confirmation. It follows no redirect,
// since one could lead away from the host that was checked.
type Client struct {
	http *http.Client
	mu   sync.Mutex
	keys map[string]*rsa.PublicKey // by SigningCertURL
}

// NewClient returns a client that sends its requests through transport (nil
// for the default).
func NewClient(transport http.RoundTripper) *Client {
	return &Client{keys: map[string]*rsa.PublicKey{}, http: &http.Client{Transport: transport, Timeout: fetchTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (c *Client) get(ctx context.Context, u *url.URL) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, ErrUnavailable
	}
	res, err := c.http.Do(req)
	if err != nil {
		// The error's text would carry the URL, and with it the
		// subscription's token.
		return nil, fmt.Errorf("%w: %s could not be reached", ErrUnavailable, u.Host)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxFetch))
	if err != nil {
		return nil, fmt.Errorf("%w: %s's answer could not be read", ErrUnavailable, u.Host)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s answered HTTP %d", ErrUnavailable, u.Host, res.StatusCode)
	}
	return body, nil
}

// key is the public key of the certificate at raw. The certificate is
// trusted because SNS's own host served it over TLS; it comes without the
// chain that would let it be checked on its own.
func (c *Client) key(ctx context.Context, raw string) (*rsa.PublicKey, error) {
	u, err := snsURL(raw)
	if err != nil {
		return nil, err
	}
	if !strings.HasSuffix(u.Path, ".pem") || u.RawQuery != "" {
		return nil, fmt.Errorf("%w: its SigningCertURL isn't a certificate's", ErrSignature)
	}
	c.mu.Lock()
	k := c.keys[raw]
	c.mu.Unlock()
	if k != nil {
		return k, nil
	}
	body, err := c.get(ctx, u)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(body)
	if block == nil {
		return nil, fmt.Errorf("%w: %s served no certificate", ErrUnavailable, u.Host)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %s served an unreadable certificate", ErrUnavailable, u.Host)
	}
	k, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok {
		return nil, fmt.Errorf("%w: its certificate has no RSA key", ErrSignature)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.keys) >= maxCertificates {
		clear(c.keys)
	}
	c.keys[raw] = k
	return k, nil
}

// Verify checks that AWS signed m, as
// https://docs.aws.amazon.com/sns/latest/dg/sns-verify-signature-of-message-verify-message-signature.html
// describes. It proves the message is SNS's, not whose topic it is from:
// the URL's token does that.
func (c *Client) Verify(ctx context.Context, m Message) error {
	var hash crypto.Hash
	var sum []byte
	switch m.SignatureVersion {
	case "1": // SHA-1, which a topic signs with unless its owner chose 2
		s := sha1.Sum([]byte(m.signed()))
		hash, sum = crypto.SHA1, s[:]
	case "2":
		s := sha256.Sum256([]byte(m.signed()))
		hash, sum = crypto.SHA256, s[:]
	default:
		return fmt.Errorf("%w: unknown SignatureVersion", ErrSignature)
	}
	sig, err := base64.StdEncoding.DecodeString(m.Signature)
	if err != nil || len(sig) == 0 {
		return fmt.Errorf("%w: unreadable Signature", ErrSignature)
	}
	key, err := c.key(ctx, m.SigningCertURL)
	if err != nil {
		return err
	}
	if rsa.VerifyPKCS1v15(key, hash, sum, sig) != nil {
		return fmt.Errorf("%w: it doesn't match the message", ErrSignature)
	}
	return nil
}

// Confirm visits a verified SubscriptionConfirmation's SubscribeURL, after
// which SNS sends the topic's messages.
func (c *Client) Confirm(ctx context.Context, m Message) error {
	u, err := snsURL(m.SubscribeURL)
	if err != nil {
		return err
	}
	if u.Query().Get("Action") != "ConfirmSubscription" {
		return fmt.Errorf("%w: its SubscribeURL confirms no subscription", ErrSignature)
	}
	_, err = c.get(ctx, u)
	return err
}
