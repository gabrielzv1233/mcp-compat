package main

import (
 "bytes"
 "encoding/json"
 "fmt"
 "io"
 "net/http"
 "net/http/httptest"
 "strings"
 "testing"
 "time"
)

const fixture=`{"jsonrpc":"2.0","id":9,"result":{"content":[{"type":"text","text":"successfully downloaded text file (SHA: abc)"},{"type":"resource","resource":{"uri":"repo://example/README.md","mimeType":"text/plain","text":"# README\nhello"}}],"structuredContent":{"content":[{"type":"text","text":"successfully downloaded text file (SHA: abc)"},{"type":"resource","resource":{"uri":"repo://example/README.md","mimeType":"text/plain","text":"# README\nhello"}}]},"_meta":{"a":"b"}}}`

func TestFlatten(t *testing.T){
 b,ok:=transformRPC([]byte(fixture));if !ok{t.Fatal("did not transform")}
 var out struct{Result struct{
  Content []struct{Type string `json:"type"`;Text string `json:"text"`} `json:"content"`
  Structured struct{Content []struct{Text string `json:"text"`} `json:"content"`} `json:"structuredContent"`
  Meta map[string]string `json:"_meta"`
 } `json:"result"`}
 if err:=json.Unmarshal(b,&out);err!=nil{t.Fatal(err)}
 c:=out.Result.Content
 if len(c)!=1||c[0].Type!="text"||!strings.Contains(c[0].Text,"# README\nhello")||!strings.Contains(c[0].Text,"SHA: abc"){t.Fatalf("lost file: %s",b)}
 if out.Result.Structured.Content[0].Text!=c[0].Text||out.Result.Meta["a"]!="b"{t.Fatalf("structured fields changed: %s",b)}
}
func TestNoTransform(t *testing.T){
 for _,s:=range []string{
  `{"result":{"content":[{"type":"text","text":"ordinary"}]}}`,
  `{"result":{"content":[{"type":"resource","resource":{"uri":"a","blob":"SGVsbG8="}}]}}`,
  `{"error":{"code":-1,"message":"bad"}}`,
  "not json",
 }{
  if _,ok:=transformRPC([]byte(s));ok{t.Errorf("unexpected transformation: %s",s)}
 }
}
func TestMixedContent(t *testing.T){
 raw:=`{"result":{"content":[{"type":"image","data":"AA","mimeType":"image/png"},{"type":"resource","resource":{"uri":"a","text":"code"}},{"type":"resource","resource":{"uri":"b","blob":"AA"}}]}}`
 b,ok:=transformRPC([]byte(raw));if !ok{t.Fatal("not transformed")}
 var result struct{Result struct{Content []struct{Type string `json:"type"`} `json:"content"`} `json:"result"`}
 if err:=json.Unmarshal(b,&result);err!=nil{t.Fatal(err)}
 c:=result.Result.Content
 if len(c)!=3||c[0].Type!="image"||c[1].Type!="text"||c[2].Type!="resource"{t.Fatalf("unexpected content %s",b)}
}
func TestEvent(t *testing.T){
 s:="id: x\r\nevent: message\r\ndata: "+fixture+"\r\n\r\n"
 out,ok:=transformEvent([]byte(s))
 if !ok||!bytes.HasPrefix(out,[]byte("id: x\r\nevent: message\r\n"))||!bytes.Contains(out,[]byte("# README")){t.Fatalf("event corrupted: %s",out)}
 if _,changed:=transformEvent([]byte(":heartbeat\n\n"));changed{t.Fatal("changed heartbeat")}
}

func serverShim(t *testing.T,handler http.Handler)*shim{
 t.Helper()
 upstream:=httptest.NewServer(handler)
 t.Cleanup(upstream.Close)
 cfg:=Config{Listen:"127.0.0.1:3100",Upstream:upstream.URL,Compatibility:Rules{
  Enabled:true,Hosts:[]string{"mcp.swaws.dev"},UserAgents:[]string{"Google"},Paths:[]string{"/mcp/MCPGroup"},RequireAuthorization:true,
 }}
 s,err:=newShim(cfg);if err!=nil{t.Fatal(err)}
 return s
}
func makeRequest(path,method string)*http.Request{
 r:=httptest.NewRequest(method,"https://mcp.swaws.dev"+path,strings.NewReader(`{"jsonrpc":"2.0","method":"tools/call","id":1}`))
 r.Header.Set("Authorization","Bearer example")
 r.Header.Set("User-Agent","Google")
 r.Header.Set("Content-Type","application/json")
 return r
}
func TestProxyTransformsMatchedJSON(t *testing.T){
 s:=serverShim(t,http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  if r.Host!="mcp.swaws.dev"||r.Header.Get("Authorization")!="Bearer example"||r.URL.RawQuery!="x=1"{t.Errorf("request modified")}
  w.Header().Set("Content-Type","application/json")
  w.Write([]byte(fixture))
 }))
 w:=httptest.NewRecorder()
 s.ServeHTTP(w,makeRequest("/mcp/MCPGroup?x=1","POST"))
 if w.Code!=200||!strings.Contains(w.Body.String(),"# README")||!strings.Contains(w.Body.String(),"[Embedded resource"){t.Fatalf("no transformed file: %s",w.Body.String())}
}
func TestPassthrough(t *testing.T){
 s:=serverShim(t,http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  w.Header().Set("Content-Type","application/json")
  w.Write([]byte(fixture))
 }))
 tests:=[]struct{name string;change func(*http.Request)}{
  {"other-user-agent",func(r *http.Request){r.Header.Set("User-Agent","ChatGPT")}},
  {"oauth",func(r *http.Request){r.URL.Path="/oauth/token"}},
  {"other-host",func(r *http.Request){r.Host="other.host"}},
  {"no-auth",func(r *http.Request){r.Header.Del("Authorization")}},
  {"not-tool",func(r *http.Request){body:=`{"method":"initialize"}`;r.Body=io.NopCloser(strings.NewReader(body));r.ContentLength=int64(len(body))}},
  {"get",func(r *http.Request){r.Method="GET"}},
  {"not-json",func(r *http.Request){r.Header.Set("Content-Type","text/plain")}},
  {"encoded",func(r *http.Request){r.Header.Set("Content-Encoding","gzip")}},
 }
 for _,tc:=range tests{t.Run(tc.name,func(t *testing.T){
  req:=makeRequest("/mcp/MCPGroup","POST");tc.change(req)
  w:=httptest.NewRecorder();s.ServeHTTP(w,req)
  if !bytes.Equal(w.Body.Bytes(),[]byte(fixture)){t.Fatalf("unmatched body changed: %s",w.Body.String())}
 })}
}
func TestFailuresRemainUnmodified(t *testing.T){
 s:=serverShim(t,http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  w.Header().Set("Content-Type","application/json")
  w.Header().Set("WWW-Authenticate",`Bearer error="invalid_token"`)
  w.WriteHeader(401);w.Write([]byte(fixture))
 }))
 w:=httptest.NewRecorder();s.ServeHTTP(w,makeRequest("/mcp/MCPGroup","POST"))
 if w.Code!=401||w.Body.String()!=fixture||!strings.Contains(w.Header().Get("WWW-Authenticate"),"invalid_token"){t.Fatal("altered auth failure")}
}
func TestSSE(t *testing.T){
 s:=serverShim(t,http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  w.Header().Set("Content-Type","text/event-stream")
  w.Write([]byte(":alive\n\nevent: message\nid: 1\ndata: {\"method\":\"notifications/progress\"}\n\n"))
  w.(http.Flusher).Flush()
  w.Write([]byte("event: message\nid: 2\ndata: "+fixture+"\n\n"))
 }))
 w:=httptest.NewRecorder();s.ServeHTTP(w,makeRequest("/mcp/MCPGroup","POST"))
 b:=w.Body.String()
 if !strings.HasPrefix(b,":alive\n\nevent: message\nid: 1\ndata: {\"method\":\"notifications/progress\"}\n\n")||!strings.Contains(b,"# README")||!strings.Contains(b,"id: 2"){t.Fatalf("bad SSE %s",b)}
}
func TestSSEStreamsBeforeEnd(t *testing.T){
 release:=make(chan struct{})
 s:=serverShim(t,http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  w.Header().Set("Content-Type","text/event-stream")
  w.Write([]byte(":alive\n\n"));w.(http.Flusher).Flush()
  <-release
  w.Write([]byte("data: "+fixture+"\n\n"))
 }))
 proxy:=httptest.NewServer(s);defer proxy.Close()
 r,_:=http.NewRequest("POST",proxy.URL+"/mcp/MCPGroup",strings.NewReader(`{"method":"tools/call"}`))
 r.Host="mcp.swaws.dev";r.Header.Set("User-Agent","Google");r.Header.Set("Authorization","Bearer example");r.Header.Set("Content-Type","application/json")
 done:=make(chan error,1)
 go func(){
  response,err:=http.DefaultClient.Do(r);if err!=nil{done<-err;return};defer response.Body.Close()
  prefix:=make([]byte,8)
  _,err=io.ReadFull(response.Body,prefix)
  if err==nil&&string(prefix)!=":alive\n\n"{err=fmt.Errorf("bad heartbeat %q",prefix)}
  done<-err
 }()
 select{
 case err:=<-done:if err!=nil{t.Error(err)}
 case <-time.After(2*time.Second):t.Error("SSE response buffered until close")
 }
 close(release)
}
func TestOversizeResponse(t *testing.T){
 giant:=`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"resource","resource":{"uri":"a","text":"`+strings.Repeat("x",2048)+`"}}]}}`
 s:=serverShim(t,http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  w.Header().Set("Content-Type","application/json")
  w.Write([]byte(giant))
 }))
 s.cfg.Compatibility.MaxResponseBytes=1024
 w:=httptest.NewRecorder();s.ServeHTTP(w,makeRequest("/mcp/MCPGroup","POST"))
 if w.Body.String()!=giant{t.Fatalf("oversized result changed")}
}
