package credentials

type Creds struct {
	SMB SMBCreds
	AWS AWSCreds
	SSH SSHCreds
}

type SSHCreds struct {
	AcceptNewHostKey bool
}

type SMBCreds struct {
	Username string
	Password string
	Domain   string
}

type AWSCreds struct {
	AccessKeyID     string
	SecretAccessKey string
	Endpoint        string
	PathStyle       bool
	Region          string
}
