REPLY = b"buildpacks-python v1\n"


def app(environ, start_response):
    start_response("200 OK", [("Content-Type", "text/plain"), ("Content-Length", str(len(REPLY)))])
    return [REPLY]
