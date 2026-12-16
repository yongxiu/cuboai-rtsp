package cloud

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	cognitoEndpoint = "https://cognito-idp.us-east-1.amazonaws.com/"
	cognitoPoolID   = "us-east-1_Wr7vffd5Y"
	cognitoClientID = "1gvbkmngl920rtp6hlbp6057ue"
	cognitoSecret   = "1ot7h8m3t83g0g4b7ais7ilcf12o44cvr9cbgad0t90kcpno56jr"

	mobileAPIBase = "https://mobile-api.getcubo.com"
	cuboAPIBase   = "https://api.getcubo.com/prod"
	defaultUA     = "okhttp/5.0.0-alpha.14 (Linux; Android 13; Pixel_7)"

	// Standard AWS Cognito SRP-6a 3072-bit prime N (RFC 3526 Group 15).
	srpNHex = "" +
		"FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD1" +
		"29024E088A67CC74020BBEA63B139B22514A08798E3404DD" +
		"EF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245" +
		"E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED" +
		"EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3D" +
		"C2007CB8A163BF0598DA48361C55D39A69163FA8FD24CF5F" +
		"83655D23DCA3AD961C62F356208552BB9ED529077096966D" +
		"670C354E4ABC9804F1746C08CA18217C32905E462E36CE3B" +
		"E39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9" +
		"DE2BCBF6955817183995497CEA956AE515D2261898FA0510" +
		"15728E5A8AAAC42DAD33170D04507A33A85521ABDF1CBA64" +
		"ECFB850458DBEF0A8AEA71575D060C7DB3970F85A6E1E4C7" +
		"ABF5AE8CDB0933D71E8C94E04A25619DCEE3D2261AD2EE6B" +
		"F12FFA06D98A0864D87602733EC86A64521F2B18177B200C" +
		"BBE117577A615D6C770988C0BAD946E208E24FA074E5AB31" +
		"43DB5BFCE0FD108E4B82D120A93AD2CAFFFFFFFFFFFFFFFF"
)

// CameraProfile contains the local TUTK credentials fetched from the CuboAI cloud API.
type CameraProfile struct {
	DeviceID string
	BabyName string
	UID      string
	Account  string
	Password string
	CameraIP string
}

// FetchCameras authenticates against CuboAI (AWS Cognito SRP + optional MFA) and
// returns the local TUTK credentials for every camera linked to the account.
func FetchCameras(ctx context.Context, email, password string, promptMFA func(challengeName string) (string, error)) ([]CameraProfile, error) {
	httpClient := &http.Client{Timeout: 20 * time.Second}

	authRes, err := cognitoSRPLogin(ctx, httpClient, email, password, promptMFA)
	if err != nil {
		return nil, fmt.Errorf("cognito login: %w", err)
	}

	uuid, err := decodeJWTSub(authRes.IDToken)
	if err != nil {
		return nil, fmt.Errorf("decode ID token: %w", err)
	}

	cuboToken, err := cuboMobileLogin(ctx, httpClient, uuid, email, authRes.AccessToken)
	if err != nil {
		return nil, fmt.Errorf("cubo mobile login: %w", err)
	}

	cams, err := fetchCameraProfiles(ctx, httpClient, cuboToken)
	if err != nil {
		return nil, fmt.Errorf("fetch camera profiles: %w", err)
	}
	return cams, nil
}

type cognitoAuthResult struct {
	AccessToken  string `json:"AccessToken"`
	IDToken      string `json:"IdToken"`
	RefreshToken string `json:"RefreshToken"`
}

type cognitoResp struct {
	ChallengeName       string            `json:"ChallengeName"`
	ChallengeParameters map[string]string `json:"ChallengeParameters"`
	Session             string            `json:"Session"`
	AuthenticationResult *cognitoAuthResult `json:"AuthenticationResult"`
	ErrorType           string            `json:"__type"`
	Message             string            `json:"message"`
}

func cognitoPost(ctx context.Context, client *http.Client, target string, payload any) (*cognitoResp, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cognitoEndpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "AWSCognitoIdentityProviderService."+target)
	req.Header.Set("User-Agent", defaultUA)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var out cognitoResp
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode cognito %s (status %d): %w", target, resp.StatusCode, err)
	}
	if resp.StatusCode >= 400 {
		msg := out.Message
		if msg == "" {
			msg = string(raw)
		}
		return nil, fmt.Errorf("%s (%d): %s", out.ErrorType, resp.StatusCode, msg)
	}
	return &out, nil
}

func secretHash(username string) string {
	mac := hmac.New(sha256.New, []byte(cognitoSecret))
	mac.Write([]byte(username + cognitoClientID))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func padHex(n *big.Int) string {
	h := strings.ToLower(n.Text(16))
	if len(h)%2 == 1 {
		h = "0" + h
	}
	if len(h) > 0 && strings.ContainsRune("89abcdef", rune(h[0])) {
		h = "00" + h
	}
	return h
}

func sha256HexBytes(hexStr string) []byte {
	raw, _ := hex.DecodeString(hexStr)
	sum := sha256.Sum256(raw)
	return sum[:]
}

func cognitoSRPLogin(ctx context.Context, client *http.Client, username, password string, promptMFA func(string) (string, error)) (*cognitoAuthResult, error) {
	N, _ := new(big.Int).SetString(srpNHex, 16)
	g := big.NewInt(2)

	// k = H(padHex(N) || padHex(g))
	kBytes := sha256HexBytes(padHex(N) + padHex(g))
	k := new(big.Int).SetBytes(kBytes)

	// Ephemeral secret a and public A = g^a mod N.
	var a, A *big.Int
	for {
		var randBytes [128]byte
		if _, err := rand.Read(randBytes[:]); err != nil {
			return nil, err
		}
		a = new(big.Int).Mod(new(big.Int).SetBytes(randBytes[:]), N)
		A = new(big.Int).Exp(g, a, N)
		if new(big.Int).Mod(A, N).Sign() != 0 {
			break
		}
	}

	initReq := map[string]any{
		"AuthFlow": "USER_SRP_AUTH",
		"ClientId": cognitoClientID,
		"AuthParameters": map[string]string{
			"USERNAME":    username,
			"SRP_A":       strings.ToLower(A.Text(16)),
			"SECRET_HASH": secretHash(username),
		},
	}
	initResp, err := cognitoPost(ctx, client, "InitiateAuth", initReq)
	if err != nil {
		return nil, err
	}
	if initResp.ChallengeName != "PASSWORD_VERIFIER" {
		return nil, fmt.Errorf("unexpected challenge %q", initResp.ChallengeName)
	}

	params := initResp.ChallengeParameters
	userIDForSRP := params["USER_ID_FOR_SRP"]
	saltHex := params["SALT"]
	srpBHex := params["SRP_B"]
	secretBlockB64 := params["SECRET_BLOCK"]

	B, ok := new(big.Int).SetString(srpBHex, 16)
	if !ok || new(big.Int).Mod(B, N).Sign() == 0 {
		return nil, errors.New("invalid SRP_B from Cognito")
	}
	salt, ok := new(big.Int).SetString(saltHex, 16)
	if !ok {
		return nil, errors.New("invalid SALT from Cognito")
	}

	// u = H(padHex(A) || padHex(B))
	uBytes := sha256HexBytes(padHex(A) + padHex(B))
	u := new(big.Int).SetBytes(uBytes)
	if u.Sign() == 0 {
		return nil, errors.New("invalid SRP u == 0")
	}

	// x = H(padHex(salt) || H(poolName + userIDForSRP + ":" + password))
	poolParts := strings.SplitN(cognitoPoolID, "_", 2)
	poolName := poolParts[1]
	userPassHash := sha256.Sum256([]byte(poolName + userIDForSRP + ":" + password))
	xBytes := sha256HexBytes(padHex(salt) + hex.EncodeToString(userPassHash[:]))
	x := new(big.Int).SetBytes(xBytes)

	// S = (B - k * g^x)^(a + u*x) mod N
	gx := new(big.Int).Exp(g, x, N)
	kgx := new(big.Int).Mul(k, gx)
	baseVal := new(big.Int).Sub(B, kgx)
	baseVal.Mod(baseVal, N)
	if baseVal.Sign() < 0 {
		baseVal.Add(baseVal, N)
	}
	expVal := new(big.Int).Add(a, new(big.Int).Mul(u, x))
	S := new(big.Int).Exp(baseVal, expVal, N)

	// HKDF key = HMAC-SHA256(HMAC-SHA256(padHex(u), padHex(S)), "Caldera Derived Key\x01")[:16]
	uRaw, _ := hex.DecodeString(padHex(u))
	sRaw, _ := hex.DecodeString(padHex(S))
	prkMac := hmac.New(sha256.New, uRaw)
	prkMac.Write(sRaw)
	prk := prkMac.Sum(nil)

	hkdfMac := hmac.New(sha256.New, prk)
	hkdfMac.Write([]byte("Caldera Derived Key\x01"))
	hkdfKey := hkdfMac.Sum(nil)[:16]

	secretBlockRaw, err := base64.StdEncoding.DecodeString(secretBlockB64)
	if err != nil {
		return nil, fmt.Errorf("decode SECRET_BLOCK: %w", err)
	}

	timestamp := time.Now().UTC().Format("Mon Jan 2 15:04:05 UTC 2006")
	sigMac := hmac.New(sha256.New, hkdfKey)
	sigMac.Write([]byte(poolName))
	sigMac.Write([]byte(userIDForSRP))
	sigMac.Write(secretBlockRaw)
	sigMac.Write([]byte(timestamp))
	signature := base64.StdEncoding.EncodeToString(sigMac.Sum(nil))

	verReq := map[string]any{
		"ClientId":      cognitoClientID,
		"ChallengeName": "PASSWORD_VERIFIER",
		"ChallengeResponses": map[string]string{
			"PASSWORD_CLAIM_SECRET_BLOCK": secretBlockB64,
			"PASSWORD_CLAIM_SIGNATURE":    signature,
			"TIMESTAMP":                   timestamp,
			"USERNAME":                    userIDForSRP,
			"SECRET_HASH":                 secretHash(userIDForSRP),
		},
	}
	verResp, err := cognitoPost(ctx, client, "RespondToAuthChallenge", verReq)
	if err != nil {
		return nil, err
	}

	if verResp.AuthenticationResult != nil {
		return verResp.AuthenticationResult, nil
	}

	// Handle MFA challenge (SMS_MFA or SOFTWARE_TOKEN_MFA).
	if verResp.ChallengeName != "" {
		if promptMFA == nil {
			return nil, fmt.Errorf("MFA required (%s) but no prompt callback provided", verResp.ChallengeName)
		}
		code, err := promptMFA(verResp.ChallengeName)
		if err != nil {
			return nil, err
		}
		code = strings.TrimSpace(code)
		mfaResponses := map[string]string{
			"USERNAME":    userIDForSRP,
			"SECRET_HASH": secretHash(userIDForSRP),
		}
		if verResp.ChallengeName == "SOFTWARE_TOKEN_MFA" {
			mfaResponses["SOFTWARE_TOKEN_MFA_CODE"] = code
		} else {
			mfaResponses["SMS_MFA_CODE"] = code
		}
		mfaReq := map[string]any{
			"ClientId":           cognitoClientID,
			"ChallengeName":      verResp.ChallengeName,
			"Session":            verResp.Session,
			"ChallengeResponses": mfaResponses,
		}
		mfaResp, err := cognitoPost(ctx, client, "RespondToAuthChallenge", mfaReq)
		if err != nil {
			return nil, err
		}
		if mfaResp.AuthenticationResult == nil {
			return nil, fmt.Errorf("MFA did not return tokens (next challenge: %s)", mfaResp.ChallengeName)
		}
		return mfaResp.AuthenticationResult, nil
	}

	return nil, errors.New("Cognito returned neither tokens nor challenge")
}

func decodeJWTSub(idToken string) (string, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return "", errors.New("malformed JWT")
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", err
	}
	var claims struct {
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return "", err
	}
	if claims.Sub == "" {
		return "", errors.New("JWT missing sub claim")
	}
	return claims.Sub, nil
}

func cuboMobileLogin(ctx context.Context, client *http.Client, uuid, username, cognitoAccessToken string) (string, error) {
	payload := map[string]any{
		"version":      "2396",
		"lang":         "en",
		"mobile_uuid":  uuid,
		"provider":     "Yun",
		"push_token":   "dummy-token",
		"timezone":     0,
		"tp":           "Android",
		"uid_p":        uuid,
		"uname_p":      username,
		"device_model": "sdk_gphone64_x86_64",
		"zone_name":    "GMT",
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, mobileAPIBase+"/v2/user/login", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", defaultUA)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("x-cb-authorization", "Bearer "+cognitoAccessToken)
	req.Header.Set("x-cspp-authorization", "")
	req.Header.Set("x-refresh-authorization", "")

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("status %d: %s", resp.StatusCode, string(raw))
	}
	var parsed struct {
		Data struct {
			AccessToken string `json:"access_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if parsed.Data.AccessToken == "" {
		return "", errors.New("empty access_token from CuboAI mobile login")
	}
	return parsed.Data.AccessToken, nil
}

var ipv4Re = regexp.MustCompile(`\b(?:[0-9]{1,3}\.){3}[0-9]{1,3}\b`)

func extractPrivateIPv4(candidates []string, fallbackJSON string) string {
	check := func(s string) string {
		ip := net.ParseIP(strings.TrimSpace(s))
		if ip == nil {
			return ""
		}
		v4 := ip.To4()
		if v4 == nil || v4.IsLoopback() || !v4.IsPrivate() {
			return ""
		}
		return v4.String()
	}
	for _, c := range candidates {
		if ip := check(c); ip != "" {
			return ip
		}
	}
	for _, m := range ipv4Re.FindAllString(fallbackJSON, -1) {
		if ip := check(m); ip != "" {
			return ip
		}
	}
	return ""
}

func fetchCameraProfiles(ctx context.Context, client *http.Client, cuboAccessToken string) ([]CameraProfile, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cuboAPIBase+"/user/cameras", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultUA)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-cspp-authorization", "Bearer "+cuboAccessToken)

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, string(raw))
	}

	var parsed struct {
		Data     []map[string]any `json:"data"`
		Profiles []struct {
			DeviceID string `json:"device_id"`
			Profile  string `json:"profile"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}

	babyByDev := make(map[string]string)
	profileJSONByDev := make(map[string]string)
	for _, p := range parsed.Profiles {
		profileJSONByDev[p.DeviceID] = p.Profile
		var pd map[string]any
		if json.Unmarshal([]byte(p.Profile), &pd) == nil {
			if name, ok := pd["baby"].(string); ok && name != "" {
				babyByDev[p.DeviceID] = name
			}
		}
	}

	strVal := func(m map[string]any, key string) string {
		if v, ok := m[key].(string); ok {
			return v
		}
		return ""
	}

	seen := make(map[string]bool)
	var out []CameraProfile
	for _, item := range parsed.Data {
		devID := strVal(item, "device_id")
		if devID == "" || seen[devID] {
			continue
		}
		seen[devID] = true
		itemJSON, _ := json.Marshal(item)
		ip := extractPrivateIPv4(
			[]string{strVal(item, "ip"), strVal(item, "local_ip"), strVal(item, "lan_ip")},
			string(itemJSON)+" "+profileJSONByDev[devID],
		)
		name := babyByDev[devID]
		if name == "" {
			name = "cubo"
		}
		out = append(out, CameraProfile{
			DeviceID: devID,
			BabyName: name,
			UID:      strVal(item, "license_id"),
			Account:  strVal(item, "dev_admin_id"),
			Password: strVal(item, "dev_admin_pwd"),
			CameraIP: ip,
		})
	}
	return out, nil
}
