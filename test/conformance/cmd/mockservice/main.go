// Command mockservice is a service of the fixture: it answers every call on its service port with
// the method, path and query it received, its body when it has one, and the soajsinjectobj the
// gateway sent. Its maintenance port answers GET /mcp/tools with the service's tools (-tools
// soajs: a soajs tool list; swagger: an OpenAPI document as YAML) and anything else as the
// heartbeat. POST /policy-check on the service port is a policy check service (policyCheck).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"regexp"
	"time"
)

// policySecret is the secret both gateways are started with (run.sh).
const policySecret = "conformance policy secret"

var requestIDField = regexp.MustCompile(`"requestId":"[^"]*"`)

// policyCheck answers an AuthZEN access evaluation request by the case of the call
// (resource.properties.params.case): allow, deny (the question as the reason, its requestId
// masked, so a case compares the questions of both gateways), plain (refused, no reason), pending
// (waiting for ap-1, allowed when repeated with it), error (500), garbage (not JSON), slow (after
// the gateway's timeout). A call without the secret is answered 401.
func policyCheck(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("x-check-secret") != policySecret {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	var q struct {
		Resource struct {
			Properties struct {
				Params map[string]interface{} `json:"params"`
			} `json:"properties"`
		} `json:"resource"`
		Context struct {
			ApprovalID interface{} `json:"approvalId"`
		} `json:"context"`
	}
	_ = json.Unmarshal(body, &q)
	allow := map[string]interface{}{"decision": true}
	switch q.Resource.Properties.Params["case"] {
	case "deny":
		masked := requestIDField.ReplaceAllString(string(body), `"requestId":"REQ"`)
		write(w, map[string]interface{}{"decision": false, "context": map[string]interface{}{"reason_user": masked, "reason_admin": "conformance"}})
	case "plain":
		write(w, map[string]interface{}{"decision": false})
	case "pending":
		if q.Context.ApprovalID == "ap-1" {
			write(w, allow)
			return
		}
		write(w, map[string]interface{}{"decision": false, "context": map[string]interface{}{"pending": map[string]interface{}{"approvalId": "ap-1", "retryAfter": 30}}})
	case "error":
		w.WriteHeader(http.StatusInternalServerError)
	case "garbage":
		_, _ = io.WriteString(w, "not json")
	case "slow":
		time.Sleep(1500 * time.Millisecond)
		write(w, allow)
	default:
		write(w, allow)
	}
}

func main() {
	port := flag.Int("port", 24100, "service port")
	maintenancePort := flag.Int("maintenance", 25100, "maintenance port")
	tools := flag.String("tools", "", "the tools GET /mcp/tools answers: soajs or swagger")
	flag.Parse()

	go func() {
		log.Fatal(http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", *maintenancePort), http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/mcp/tools" {
					switch *tools {
					case "soajs":
						w.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(w, soajsTools)
						return
					case "swagger":
						write(w, map[string]interface{}{"result": true, "data": map[string]interface{}{"swagger": swaggerTools}})
						return
					}
				}
				write(w, map[string]interface{}{"result": true})
			})))
	}()
	log.Fatal(http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", *port), http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/policy-check" {
				policyCheck(w, r)
				return
			}
			// the soajsinjectobj the gateway sent, parsed: written back in a canonical key order
			var inject interface{}
			if h := r.Header.Get("soajsinjectobj"); h != "" {
				if err := json.Unmarshal([]byte(h), &inject); err != nil {
					inject = "unparsable: " + h
				}
			}
			data := map[string]interface{}{
				"method": r.Method,
				"path":   r.URL.Path,
				"query":  r.URL.RawQuery,
				"inject": inject,
			}
			if body, _ := io.ReadAll(r.Body); len(body) > 0 {
				data["body"] = string(body)
			}
			write(w, map[string]interface{}{"result": true, "data": data})
		})))
}

func write(w http.ResponseWriter, body interface{}) {
	raw, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

// soajsTools are the tools a soajs service builds from its config.js: label, method and route,
// the schema of its inputs with their validation description, and where each input goes.
const soajsTools = `{"result":true,"data":{"tools":[
{"m":"get","v":"/public/hello","l":"Say hello","group":"Hello","inputSchema":{"type":"object","properties":{"name":{"type":"string","description":"Who to greet"},"tags":{"type":"array","items":{"type":"string"}}}},"fields":{"name":{"in":"query","path":["name"]},"tags":{"in":"query","path":["tags"]}}},
{"m":"get","v":"/private/hello","l":"Say hello to a signed-in user","group":"Hello","inputSchema":{"type":"object","properties":{}},"fields":{}},
{"m":"post","v":"/private/item","l":"Create an item","group":"Item","inputSchema":{"type":"object","properties":{"name":{"type":"string","description":"The item's name"},"size":{"type":"object","properties":{"w":{"type":"integer"}}}},"required":["name"]},"fields":{"name":{"in":"body","path":["name"]},"size":{"in":"body","path":["dim","size"]}}},
{"m":"put","v":"/private/item/:id","operationId":"updateItem","l":"Update an item","group":"Item","inputSchema":{"type":"object","properties":{"id":{"type":"string","description":"The item's id"},"name":{"type":"string"}},"required":["id"]},"fields":{"id":{"in":"params","path":["id"]},"name":{"in":"body","path":["name"]}}},
{"m":"patch","v":"/private/item/:id","l":"Patch an item","group":"Item","inputSchema":{"type":"object","properties":{"id":{"type":"string"}}},"fields":{"id":{"in":"params","path":["id"]}}},
{"m":"delete","v":"/private/item/:id","l":"","group":"Item","inputSchema":{"type":"object","properties":{"id":{"type":"string"},"force":{"type":"boolean"}}},"fields":{"id":{"in":"params","path":["id"]},"force":{"in":"query","path":["force"]}}},
{"m":"post","v":"/policy/:case","operationId":"policyCase","l":"A call the policy check answers by its case","group":"Policy","inputSchema":{"type":"object","properties":{"case":{"type":"string"},"note":{"type":"string"}},"required":["case"]},"fields":{"case":{"in":"params","path":["case"]},"note":{"in":"body","path":["note"]}}},
{"m":"get","v":"/private/admin","l":"Not in the package","inputSchema":{"type":"object","properties":{}},"fields":{}},
{"m":"get","l":"No route"}
]}}`

// swaggerTools is the OpenAPI document of a service built with an SDK.
const swaggerTools = `openapi: 3.0.1
info:
  title: other
  version: "1"
paths:
  /throttled:
    get:
      operationId: throttledCall
      summary: A throttled call
  /hello:
    parameters:
      - name: lang
        in: query
        schema:
          type: string
        description: The language
    get:
      summary: Hello from the other service
      tags: [Hello]
      parameters:
        - $ref: '#/components/parameters/Polite'
    post:
      summary: Not in the package
      requestBody:
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/Greeting'
components:
  parameters:
    Polite:
      name: polite
      in: query
      required: true
      schema:
        type: boolean
        nullable: true
  schemas:
    Greeting:
      type: object
      required: [text, id]
      properties:
        id:
          type: string
          readOnly: true
        text:
          type: string
          example: hi
`
