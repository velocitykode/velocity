package validate_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"go.vel.build/velocity/log"
	"go.vel.build/velocity/page"
	"go.vel.build/velocity/problem"
	"go.vel.build/velocity/validate"
	"go.vel.build/velocity/web"
)

// The six examples from the validate proposal, run through the real router.
// Type names carry the example's name, since they share one package.

// invalid is the start of every 422 body for request id req-7f3a.
const invalid = `{"type":"about:blank","title":"Unprocessable Entity","status":422,"class":"invalid","request_id":"req-7f3a"`

// exampleRouter returns a router with the routes of the examples.
func exampleRouter(t *testing.T) *web.Router {
	t.Helper()
	logger, err := log.NewWriter(log.DefaultConfig(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}

	pages, err := page.New(page.Config{Root: `<html><head>{{.Assets}}</head><body>{{.Page}}</body></html>`, Version: "v1"})
	if err != nil {
		t.Fatal(err)
	}

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Use(pages.Middleware)
	r.Handle("POST /api/users", createUser(&userStore{}))
	r.Handle("PUT /users/{id}", updateName(pages, &renameStore{}))
	r.Handle("PUT /api/users/{id}/profile", func(w http.ResponseWriter, req *http.Request) error {
		var in profile
		return validate.JSON(w, req, &in)
	})
	r.Handle("POST /api/signup", func(w http.ResponseWriter, req *http.Request) error {
		var in signupOwnRule
		return validate.JSON(w, req, &in)
	})
	r.Handle("POST /api/v2/users", createUnique(&uniqueStore{}))

	return r
}

// send sends body to the router and checks the status, the content type and
// the body.
func send(t *testing.T, r http.Handler, method, path, body string, status int, ctype, want string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(web.RequestIDHeader, "req-7f3a")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != status || rec.Header().Get("Content-Type") != ctype || rec.Body.String() != want {
		t.Errorf("%s %s %s\ngot  %d %s %s\nwant %d %s %s", method, path, body, rec.Code, rec.Header().Get("Content-Type"), rec.Body, status, ctype, want)
	}

	return rec
}

// Example 1: a JSON API, create a user.

// newUser is the body of POST /api/users.
type newUser struct {
	Name  string `json:"name"`
	Email string `json:"email"`
	Age   int    `json:"age"`
	Role  string `json:"role"`
}

// Validate checks the body.
func (in newUser) Validate() error {
	var errs validate.Errors
	errs.Check("name", validate.Required(in.Name), validate.MaxLen(in.Name, 100))
	errs.Check("email", validate.Required(in.Email), validate.Email(in.Email))
	errs.Check("age", validate.Min(in.Age, 18), validate.Max(in.Age, 130))
	errs.Check("role", validate.Required(in.Role), validate.OneOf(in.Role, "admin", "member"))

	return errs.Err()
}

// user is the user the store returns.
type user struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// userStore stands for an app's user store.
type userStore struct{}

// Add returns a new user.
func (s *userStore) Add(ctx context.Context, name, email string, age int, role string) (user, error) {
	return user{ID: 8, Name: name}, nil
}

// createUser adds a user and answers with it as JSON.
func createUser(store *userStore) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		// Read and check the body.
		var in newUser
		if err := validate.JSON(w, r, &in); err != nil {
			return err
		}

		// Add the user.
		u, err := store.Add(r.Context(), in.Name, in.Email, in.Age, in.Role)
		if err != nil {
			return fmt.Errorf("create user: %w", err)
		}

		return web.JSON(w, u)
	}
}

// TestExampleCreateUser checks example 1: each field breaks a rule, a value
// of the wrong type, and a good body.
func TestExampleCreateUser(t *testing.T) {
	r := exampleRouter(t)

	// Every field breaks a rule.
	send(t, r, "POST", "/api/users", `{"name":"","email":"ada@","age":12,"role":"owner"}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/name","detail":"This field is required."},`+
			`{"pointer":"#/email","detail":"Enter an email address such as name@example.com."},`+
			`{"pointer":"#/age","detail":"Must be at least 18."},`+
			`{"pointer":"#/role","detail":"Choose one of the listed values."}]}`+"\n")

	// A value of the wrong type stops before Validate.
	send(t, r, "POST", "/api/users", `{"name":"Ada","email":"ada@example.com","age":"twelve","role":"admin"}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/age","detail":"This value has the wrong type."}]}`+"\n")

	// A good body adds the user.
	send(t, r, "POST", "/api/users", `{"name":"Ada","email":"ada@example.com","age":36,"role":"admin"}`, 200, "application/json",
		`{"id":8,"name":"Ada"}`+"\n")

	// A body that is not JSON is 422 without fields.
	send(t, r, "POST", "/api/users", `{"name":`, 422, "application/problem+json", invalid+"}\n")
}

// Example 2: an Inertia form, the users rename. Page is not changed yet, so
// a field error answers as it does for an API request.

// errNameTaken stands for a store error for a name another user has.
var errNameTaken = errors.New("users: name taken")

// renameStore stands for the app's store; "Grace" is taken.
type renameStore struct{}

// Rename refuses the name Grace.
func (s *renameStore) Rename(ctx context.Context, id, name string) error {
	if name == "Grace" {
		return errNameTaken
	}

	return nil
}

// updateName saves the name the form sends, then redirects back to the
// user's page.
func updateName(pages *page.Engine, store *renameStore) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		// Read and check the form.
		var in rename
		if err := validate.JSON(w, r, &in); err != nil {
			return err
		}

		// Save the name; a taken name is a field error.
		id := r.PathValue("id")
		err := store.Rename(r.Context(), id, in.Name)
		if errors.Is(err, errNameTaken) {
			var errs validate.Errors
			errs.Add("name", "That name is taken.")

			return errs.Err()
		}

		if err != nil {
			return fmt.Errorf("update user %q: %w", id, err)
		}

		return pages.Redirect(w, r, "/users/"+id)
	}
}

// TestExampleRename checks example 2: a taken name, an empty name, and a
// good name.
func TestExampleRename(t *testing.T) {
	r := exampleRouter(t)

	// A taken name is a field error from Add.
	send(t, r, "PUT", "/users/7", `{"name":"Grace"}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/name","detail":"That name is taken."}]}`+"\n")

	// A name of only spaces is required.
	send(t, r, "PUT", "/users/7", `{"name":"  "}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/name","detail":"This field is required."}]}`+"\n")

	// A good name redirects to the user's page.
	rec := send(t, r, "PUT", "/users/7", `{"name":"Ada Lovelace"}`, 303, "", "")
	if loc := rec.Header().Get("Location"); loc != "/users/7" {
		t.Errorf("Location = %q", loc)
	}
}

// Example 3: nested input and a list.

// profileAddress is part of a profile.
type profileAddress struct {
	City string `json:"city"`
	Zip  string `json:"zip"`
}

// profile is the body of PUT /api/users/{id}/profile.
type profile struct {
	Address profileAddress `json:"address"`
	Tags    []string       `json:"tags"`
}

// Validate checks the body.
func (in profile) Validate() error {
	var errs validate.Errors
	errs.Check("address.city", validate.Required(in.Address.City))
	errs.Check("address.zip", validate.MaxLen(in.Address.Zip, 10))
	for i, tag := range in.Tags {
		errs.Check("tags."+strconv.Itoa(i), validate.Required(tag), validate.MaxLen(tag, 20))
	}

	return errs.Err()
}

// TestExampleNested checks example 3: dotted paths become JSON Pointers.
func TestExampleNested(t *testing.T) {
	r := exampleRouter(t)

	// Nested fields and list items each get a pointer.
	send(t, r, "PUT", "/api/users/7/profile", `{"address":{"city":"","zip":"12345678901"},"tags":["go","","a-very-long-tag-name-here"]}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/address/city","detail":"This field is required."},`+
			`{"pointer":"#/address/zip","detail":"Use 10 characters or fewer."},`+
			`{"pointer":"#/tags/1","detail":"This field is required."},`+
			`{"pointer":"#/tags/2","detail":"Use 20 characters or fewer."}]}`+"\n")

	// A wrong type deep in the input names its path.
	send(t, r, "PUT", "/api/users/7/profile", `{"address":{"city":"Oslo"},"tags":["go",5]}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/tags/1","detail":"This value has the wrong type."}]}`+"\n")

	// A good body answers with no content, as the handler writes none.
	send(t, r, "PUT", "/api/users/7/profile", `{"address":{"city":"Oslo","zip":"0150"},"tags":["go"]}`, 200, "", "")
}

// Example 4: an app's own rule.

// username fails a name that is not 3 to 20 lowercase letters, digits or dashes.
func username(s string) string {
	ok := len(s) >= 3 && len(s) <= 20
	for _, c := range []byte(s) {
		ok = ok && ('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-')
	}

	if s != "" && !ok {
		return "Use 3 to 20 lowercase letters, digits or dashes."
	}

	return ""
}

// signupOwnRule is the body of POST /api/signup.
type signupOwnRule struct {
	Username string `json:"username"`
	Email    string `json:"email"`
}

// Validate checks the body.
func (in signupOwnRule) Validate() error {
	var errs validate.Errors
	errs.Check("username", validate.Required(in.Username), username(in.Username))
	errs.Check("email", validate.Required(in.Email), validate.Email(in.Email))

	return errs.Err()
}

// TestExampleOwnRule checks example 4: an app's rule beside the built-ins.
func TestExampleOwnRule(t *testing.T) {
	r := exampleRouter(t)

	send(t, r, "POST", "/api/signup", `{"username":"Ada Lovelace","email":"ada@example.com"}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/username","detail":"Use 3 to 20 lowercase letters, digits or dashes."}]}`+"\n")

	send(t, r, "POST", "/api/signup", `{"username":"","email":""}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/username","detail":"This field is required."},`+
			`{"pointer":"#/email","detail":"This field is required."}]}`+"\n")

	send(t, r, "POST", "/api/signup", `{"username":"ada-l","email":"ada@example.com"}`, 200, "", "")
}

// Example 5: a rule that needs the database, unique email.

// errEmailTaken stands for the store's error for a unique index violation.
var errEmailTaken = errors.New("users: email taken")

// uniqueUser is the body of POST /api/v2/users.
type uniqueUser struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Validate checks the body.
func (in uniqueUser) Validate() error {
	var errs validate.Errors
	errs.Check("name", validate.Required(in.Name))
	errs.Check("email", validate.Required(in.Email), validate.Email(in.Email))

	return errs.Err()
}

// uniqueStore stands for the app's store; ada@example.com is taken.
type uniqueStore struct{}

// Add refuses ada@example.com.
func (s *uniqueStore) Add(ctx context.Context, name, email string) (map[string]any, error) {
	if email == "ada@example.com" {
		return nil, errEmailTaken
	}

	return map[string]any{"id": 9}, nil
}

// createUnique adds a user; an email in use is a field error.
func createUnique(store *uniqueStore) web.Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		// Read and check the body.
		var in uniqueUser
		if err := validate.JSON(w, r, &in); err != nil {
			return err
		}

		// Add the user; the database's unique index has the last word.
		u, err := store.Add(r.Context(), in.Name, in.Email)
		if errors.Is(err, errEmailTaken) {
			var errs validate.Errors
			errs.Add("email", "That email is already in use.")

			return errs.Err()
		}

		if err != nil {
			return fmt.Errorf("create user: %w", err)
		}

		return web.JSON(w, u)
	}
}

// TestExampleUnique checks example 5: the store's error becomes a field.
func TestExampleUnique(t *testing.T) {
	r := exampleRouter(t)

	send(t, r, "POST", "/api/v2/users", `{"name":"Ada","email":"ada@example.com"}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/email","detail":"That email is already in use."}]}`+"\n")

	send(t, r, "POST", "/api/v2/users", `{"name":"Grace","email":"grace@example.com"}`, 200, "application/json",
		`{"id":9}`+"\n")
}

// Example 6: testing a Validate method.

// TestNewUserValidate checks example 6 as the page shows it.
func TestNewUserValidate(t *testing.T) {
	in := newUser{Name: "Ada", Email: "ada@", Age: 12, Role: "owner"}

	f, ok := errors.AsType[*problem.Fields](in.Validate())
	if !ok {
		t.Fatal("want field errors")
	}

	want := []problem.Field{
		{Path: []string{"email"}, Detail: "Enter an email address such as name@example.com."},
		{Path: []string{"age"}, Detail: "Must be at least 18."},
		{Path: []string{"role"}, Detail: "Choose one of the listed values."},
	}
	if !reflect.DeepEqual(f.List, want) {
		t.Errorf("got %v, want %v", f.List, want)
	}
}

// TestNewUserValid checks a good newUser passes.
func TestNewUserValid(t *testing.T) {
	in := newUser{Name: "Ada", Email: "ada@example.com", Age: 36, Role: "admin"}
	if err := in.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}
}

// limitRouter returns a router whose routes read bodies with validate, and
// the buffer its log goes to.
func limitRouter(t *testing.T) (*web.Router, *bytes.Buffer) {
	t.Helper()
	var out bytes.Buffer
	logger, err := log.NewWriter(log.DefaultConfig(), &out)
	if err != nil {
		t.Fatal(err)
	}

	r, err := web.New(web.DefaultConfig(), logger)
	if err != nil {
		t.Fatal(err)
	}

	r.Handle("POST /small", func(w http.ResponseWriter, req *http.Request) error {
		var in newUser
		return validate.JSONLimit(w, req, &in, 64)
	})
	r.Handle("POST /users", func(w http.ResponseWriter, req *http.Request) error {
		var in newUser
		return validate.JSON(w, req, &in)
	})
	r.Handle("POST /bad", func(w http.ResponseWriter, req *http.Request) error {
		var in newUser
		return validate.JSON(w, req, in)
	})
	r.Handle("POST /nolimit", func(w http.ResponseWriter, req *http.Request) error {
		var in newUser
		return validate.JSONLimit(w, req, &in, 0)
	})

	return r, &out
}

// TestBodyTooLarge checks a body over the limit answers 413 with class
// "too large", through the router, for JSON and JSONLimit.
func TestBodyTooLarge(t *testing.T) {
	r, _ := limitRouter(t)
	want := `{"type":"about:blank","title":"` + http.StatusText(413) + `","status":413,"class":"too large","request_id":"req-7f3a"}` + "\n"
	if want != `{"type":"about:blank","title":"Request Entity Too Large","status":413,"class":"too large","request_id":"req-7f3a"}`+"\n" {
		t.Fatalf("StatusText(413) = %q", http.StatusText(413))
	}

	send(t, r, "POST", "/small", `{"name":"`+strings.Repeat("a", 60)+`"}`, 413, "application/problem+json", want)
	send(t, r, "POST", "/users", strings.Repeat(" ", validate.MaxBody+1), 413, "application/problem+json", want)

	// Under the small cap the body is read and checked.
	send(t, r, "POST", "/small", `{"age":"x"}`, 422, "application/problem+json",
		invalid+`,"errors":[{"pointer":"#/age","detail":"This value has the wrong type."}]}`+"\n")
}

// TestBadCallAnswers500 checks a call to JSON that is a bug in the app
// answers 500, as any error without a class does.
func TestBadCallAnswers500(t *testing.T) {
	r, out := limitRouter(t)
	want := `{"type":"about:blank","title":"Internal Server Error","status":500,"class":"internal","request_id":"req-7f3a"}` + "\n"
	send(t, r, "POST", "/bad", `{}`, 500, "application/problem+json", want)
	send(t, r, "POST", "/nolimit", `{}`, 500, "application/problem+json", want)

	if !strings.Contains(out.String(), "validate: JSON needs a non-nil pointer") || !strings.Contains(out.String(), "validate: JSONLimit needs a limit above zero") {
		t.Errorf("log lacks the bad-call errors: %s", out)
	}
}

// TestWrongTypeCauseInLogOnly checks the decoder's cause for a value of the
// wrong type reaches the log and not the body.
func TestWrongTypeCauseInLogOnly(t *testing.T) {
	r, out := limitRouter(t)
	body := invalid + `,"errors":[{"pointer":"#/age","detail":"This value has the wrong type."}]}` + "\n"
	rec := send(t, r, "POST", "/users", `{"age":"twelve"}`, 422, "application/problem+json", body)

	if !strings.Contains(out.String(), "cannot decode JSON string into Go int") || !strings.Contains(out.String(), "invalid input: age: This value has the wrong type.: ") {
		t.Errorf("log lacks the cause: %s", out)
	}

	if strings.Contains(rec.Body.String(), "unmarshal") || strings.Contains(rec.Body.String(), "twelve") {
		t.Errorf("body leaks the cause: %s", rec.Body)
	}
}
