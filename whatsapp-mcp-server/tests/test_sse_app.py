from starlette.testclient import TestClient

from main import build_sse_app


def test_sse_app_serves_the_sse_endpoint():
    app = build_sse_app()
    assert "/sse" in {getattr(route, "path", None) for route in app.routes}


def test_sse_app_takes_client_messages():
    # A client posts its messages here after opening /sse; without a session id
    # the SSE transport refuses the message rather than the route being missing.
    response = TestClient(build_sse_app()).post("/messages/", json={})
    assert response.status_code == 400
