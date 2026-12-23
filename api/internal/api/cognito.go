package api

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	cip "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider"
	ciptypes "github.com/aws/aws-sdk-go-v2/service/cognitoidentityprovider/types"
)

// Cognito is the Directory: the family's user pool.
type Cognito struct {
	Client *cip.Client
	PoolID string
}

// Operators and admins: everyone is an operator, admins are in both groups.
const OperatorGroup = "garage-operators"

// Invite makes the user with a verified email; Cognito emails them a
// temporary password, which managed login asks them to change on first
// sign-in. Then they can add a passkey.
func (c *Cognito) Invite(ctx context.Context, email, name, role string) (string, error) {
	out, err := c.Client.AdminCreateUser(ctx, &cip.AdminCreateUserInput{
		UserPoolId: &c.PoolID,
		Username:   &email,
		UserAttributes: []ciptypes.AttributeType{
			{Name: aws.String("email"), Value: &email},
			{Name: aws.String("email_verified"), Value: aws.String("true")},
			{Name: aws.String("name"), Value: &name},
		},
		DesiredDeliveryMediums: []ciptypes.DeliveryMediumType{ciptypes.DeliveryMediumTypeEmail},
	})
	var exists *ciptypes.UsernameExistsException
	if errors.As(err, &exists) {
		return "", ErrExists
	}
	if err != nil {
		return "", err
	}
	sub := ""
	for _, a := range out.User.Attributes {
		if aws.ToString(a.Name) == "sub" {
			sub = aws.ToString(a.Value)
		}
	}
	if sub == "" {
		return "", fmt.Errorf("new user %s has no sub", aws.ToString(out.User.Username))
	}
	groups := []string{OperatorGroup}
	if role == RoleAdmin {
		groups = append(groups, AdminGroup)
	}
	for _, g := range groups {
		if _, err := c.Client.AdminAddUserToGroup(ctx, &cip.AdminAddUserToGroupInput{
			UserPoolId: &c.PoolID, Username: out.User.Username, GroupName: aws.String(g),
		}); err != nil {
			return "", fmt.Errorf("adding to %s: %w", g, err)
		}
	}
	return sub, nil
}

// Replace deletes the user with that email, passkeys and all, and invites
// them again. A disabled account can't be invited, and enabling it would bring
// its old password and passkeys back.
func (c *Cognito) Replace(ctx context.Context, email, name, role string) (string, error) {
	_, err := c.Client.AdminDeleteUser(ctx, &cip.AdminDeleteUserInput{UserPoolId: &c.PoolID, Username: &email})
	var gone *ciptypes.UserNotFoundException
	if err != nil && !errors.As(err, &gone) {
		return "", fmt.Errorf("deleting the old account: %w", err)
	}
	return c.Invite(ctx, email, name, role)
}

// Passkeys counts the user's registered passkeys (up to 20 per user).
func (c *Cognito) Passkeys(ctx context.Context, accessToken string) (int, error) {
	n := 0
	var next *string
	for {
		out, err := c.Client.ListWebAuthnCredentials(ctx, &cip.ListWebAuthnCredentialsInput{
			AccessToken: &accessToken, NextToken: next,
		})
		if err != nil {
			return 0, err
		}
		n += len(out.Credentials)
		if out.NextToken == nil {
			return n, nil
		}
		next = out.NextToken
	}
}

// Disable signs the user out on every device (their refresh tokens stop
// working) and stops them signing in again.
func (c *Cognito) Disable(ctx context.Context, sub string) error {
	users, err := c.Client.ListUsers(ctx, &cip.ListUsersInput{
		UserPoolId: &c.PoolID,
		Filter:     aws.String(fmt.Sprintf("sub = %q", sub)),
		Limit:      aws.Int32(1),
	})
	if err != nil {
		return err
	}
	if len(users.Users) == 0 {
		return ErrNotFound
	}
	username := users.Users[0].Username
	if _, err := c.Client.AdminUserGlobalSignOut(ctx, &cip.AdminUserGlobalSignOutInput{
		UserPoolId: &c.PoolID, Username: username,
	}); err != nil {
		return err
	}
	_, err = c.Client.AdminDisableUser(ctx, &cip.AdminDisableUserInput{UserPoolId: &c.PoolID, Username: username})
	return err
}
