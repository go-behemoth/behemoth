# Gateways

A gateway in front of your services can ask Behemoth who each request is from, and pass the request on only when its user is signed in. The service behind the gateway reads the user's ID from a header, and needs no authentication code. This is often called forward authentication.

The gateway asks [`GET /session`](sessions.md#read-the-current-session), which every Behemoth application has. There is nothing to turn on.

## How it works

| Step | Who | What happens |
| --- | --- | --- |
| 1 | client | sends its request to the gateway, with its session cookie or bearer token |
| 2 | gateway | sends `GET /session` to Behemoth, with the same cookie or bearer token |
| 3 | Behemoth | answers `200` with the user in headers, or `401` |
| 4 | gateway | on `200`, copies the headers onto the request and passes it to the service. On `401`, refuses the request |

An answer with status `200` has these headers:

| Header | Value |
| --- | --- |
| `X-Auth-User-Id` | The ID of the user |
| `X-Auth-Session-Id` | The ID of the session. It is not a credential. |

No other answer has them. In Go, the names are `httpapi.AuthUserIDHeader` and `httpapi.AuthSessionIDHeader`.

The gateway asks for every request, so a user who signs out is refused from the next request on. When Behemoth can't check the session, because its database is down for example, it answers `500`, and nginx and Traefik then refuse the request with a `500`.

## Set up nginx

nginx needs its `auth_request` module, which the official image has. In this example, Behemoth listens on `behemoth:8080` and the service on `orders:8080`:

```nginx
location /orders/ {
    auth_request     /_session;
    auth_request_set $auth_user_id    $upstream_http_x_auth_user_id;
    auth_request_set $auth_session_id $upstream_http_x_auth_session_id;
    auth_request_set $auth_cookie     $upstream_http_set_cookie;

    # These replace a value that the client sent.
    proxy_set_header X-Auth-User-Id    $auth_user_id;
    proxy_set_header X-Auth-Session-Id $auth_session_id;
    # The session cookie with its new date, when the check extended the session.
    add_header       Set-Cookie        $auth_cookie always;
    proxy_pass       http://orders:8080;
}

location = /_session {
    internal;
    proxy_pass              http://behemoth:8080/api/auth/session;
    proxy_pass_request_body off;
    proxy_set_header        Content-Length "";
}
```

nginx answers a refused request with its own `401` page, without Behemoth's error code.

## Set up Traefik

Add a `forwardAuth` middleware to the service's router:

```yaml
http:
  routers:
    orders:
      rule: PathPrefix(`/orders/`)
      service: orders
      middlewares: [session]
  middlewares:
    session:
      forwardAuth:
        address: http://behemoth:8080/api/auth/session
        trustForwardHeader: false
        # Traefik replaces a value that the client sent.
        authResponseHeaders: [X-Auth-User-Id, X-Auth-Session-Id]
        # The session cookie with its new date, when the check extended the session.
        addAuthCookiesToResponse: [session_token]
        maxResponseBodySize: 65536
  services:
    orders:
      loadBalancer:
        servers:
          - url: http://orders:8080
```

`session_token` is the default name of the session cookie. Traefik answers a refused request with Behemoth's response, which has the error code in its body.

## Keep the headers trustworthy

The service believes whatever is in `X-Auth-User-Id`, so follow these rules:

- **Let only the gateway reach the service.** Anyone who can connect to the service directly can send the header with any user's ID.
- **Have the gateway set both headers itself on every route to the service,** as the examples do. On a route without the check, remove them, or the client's own values reach the service.
- **Watch for the underscore form.** Traefik passes a client's `X_Auth_User_Id` on, and nginx drops it by default. Frameworks that turn header names into variables, as CGI and WSGI do, can't tell it from `X-Auth-User-Id`. Remove it at the gateway when your service runs on one.
- **Refuse a request without the header** in the service. It didn't come through the check.

## Plan for cookies

With a cookie delivery:

- The browser has to send the session cookie to the gateway. Serve Behemoth and the services from one host, or set `CookieDomain` to a domain that covers both. See [Cookie attributes](sessions.md#cookie-attributes).
- The check doesn't protect your services from cross-site requests. Behemoth's [origin check](sessions.md#cross-site-requests) covers its own routes. The default `SameSite=Lax` keeps the cookie out of most cross-site requests that change something. With `SameSite=None`, check the `Origin` header in the service.
- The check counts as a use of the session. With [rolling expiration](sessions.md#rolling-expiration), it can extend the session, and the answer then has the cookie with its new date. Pass that cookie on, as the examples do. Without it, the browser drops the cookie on the old date.

## Check a session without a gateway

A service that receives the user's session token can send the same request itself:

```bash
curl http://behemoth:8080/api/auth/session --cookie 'session_token=r8_x6fau4053kWPOukmnuUFxoY8iz...'
```

With the header and body deliveries, send `Authorization: Bearer <token>` in place of the cookie. On `401`, the user isn't signed in. On a `500` or no answer, the service doesn't know, and should report an error and leave the user signed in.

To avoid a call for each request, use [session tokens](session-tokens.md). The service checks them on its own, and a session that has ended keeps working there until its token expires.
