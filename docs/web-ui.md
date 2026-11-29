# Podinfo Web UI

Podinfo serves its web UI at `/` to browsers, other clients get the runtime information as JSON.
The UI is plain HTML, CSS and JavaScript embedded in the binary, and makes no requests to other origins.

![podinfo-ui](https://raw.githubusercontent.com/stefanprodan/podinfo/gh-pages/screens/podinfo-ui-v7.png)

The page polls the API every two seconds and shows the version and the pod that answered.
The bar shows each version's share of the last 30 responses, so a canary or blue/green rollout
is visible as it happens. When the API stops answering, the page says since when, dims the
stale data and recovers on its own.

The Ping button posts to `/api/echo`, which forwards the call to the backends set with `--backend-url`.

## Spec sheet

The info button opens a spec sheet of the pod that answered: the runtime information, the environment
variables and the request headers, with secret values masked. It is refreshed on every poll from `/api/pod`.

![podinfo-ui-sheet](https://raw.githubusercontent.com/stefanprodan/podinfo/gh-pages/screens/podinfo-ui-v7-sheet.png)

## Traffic map

The map button draws the [echo call graph](api.md#echo-call-graph): the browser, the pod that answered
and the backends chained below it with `--backend-url`. A pod without backends, or one older than the
call graph, is drawn alone. The [microservices](microservices.md) example runs a graph of seven services to try it on.

While the map is open, the page posts to `/api/echo` every ten seconds, and the Ping button adds an echo
of its own. Polling pauses while the page is hidden. An echo fails after five seconds without an answer.
The map then shows when the echo failed, dims the last graph and keeps retrying.

![podinfo-ui-map](https://raw.githubusercontent.com/stefanprodan/podinfo/gh-pages/screens/podinfo-ui-v7-map.png)

Each echo sends a packet out along every call and back once the calls below it have answered.
A packet crosses slower on a call that took 100 ms or more of its own time. A call keeps its previous
time until its response is back. A failed call shows its reason, such as "connection refused" or
"HTTP 500", when the packet reaches it, and a call that got no answer breaks off on the way.

The map holds still while the packets travel, and an echo that answers in the meantime is drawn when
they land. When the graph changes between echoes, the hops that stay glide to their new places,
a backend that is gone fades out and a new one appears as the first packet reaches it.
With reduced motion the map updates without packets. The background keeps its color while the map
is open.

Wide screens draw the graph left to right. Phones, and graphs too deep for the window, draw it
top to bottom as a list. Either scrolls when it is taller than the map.

## Configuration

| Flag           | Description                                                                              |
|----------------|------------------------------------------------------------------------------------------|
| `--ui-color`   | Background color, defaults to the blue `#1f4e8c`; `#17694f` is the green that goes with it |
| `--ui-message` | Greeting, defaults to `greetings from podinfo`                                           |
| `--ui-logo`    | Image URL, defaults to the embedded one                                                  |

The text color adapts to the background. The Helm chart sets the three flags from its `ui` values, the Timoni module sets the color and the message.

## Demo

To see the UI during a canary release without a cluster, run `make run-ui-demo` and open `http://localhost:9898`.
