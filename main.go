package main

import (
 "bufio"
 "bytes"
 "context"
 "encoding/json"
 "errors"
 "flag"
 "fmt"
 "io"
 "log"
 "net"
 "net/http"
 "net/http/httputil"
 "net/url"
 "os"
 "strconv"
 "strings"
 "time"
)

type Config struct {
 Listen string `json:"listen"`
 Upstream string `json:"upstream"`
 Compatibility Rules `json:"compatibility"`
}
type Rules struct {
 Enabled bool `json:"enabled"`
 Hosts []string `json:"hosts"`
 UserAgents []string `json:"user_agents"`
 Paths []string `json:"paths"`
 RequireAuthorization bool `json:"require_authorization"`
 MaxRequestBytes int64 `json:"max_request_bytes"`
 MaxResponseBytes int64 `json:"max_response_bytes"`
}

func loadConfig(path string) (Config,error) {
 var cfg Config
 f,err:=os.Open(path);if err!=nil{return cfg,err};defer f.Close()
 decoder:=json.NewDecoder(f);decoder.DisallowUnknownFields()
 if err=decoder.Decode(&cfg);err!=nil{return cfg,err}
 if err=decoder.Decode(new(any));err!=io.EOF{return cfg,errors.New("expected exactly one JSON config object")}
 return cfg,cfg.validate()
}
func (c *Config)validate()error{
 if c.Listen==""||c.Upstream==""{return errors.New("listen and upstream are required")}
 if _,_,err:=net.SplitHostPort(c.Listen);err!=nil{return fmt.Errorf("listen: %w",err)}
 u,err:=url.Parse(c.Upstream)
 if err!=nil||u.Host==""||(u.Scheme!="http"&&u.Scheme!="https")||u.User!=nil||u.Path!=""||u.RawQuery!=""||u.Fragment!=""{
  return errors.New("upstream must be an http(s) origin with no path or credentials")
 }
 p:=&c.Compatibility
 if p.MaxRequestBytes==0{p.MaxRequestBytes=1<<20}
 if p.MaxResponseBytes==0{p.MaxResponseBytes=8<<20}
 if p.MaxRequestBytes<1024||p.MaxRequestBytes>8<<20{return errors.New("max_request_bytes out of range")}
 if p.MaxResponseBytes<1024||p.MaxResponseBytes>64<<20{return errors.New("max_response_bytes out of range")}
 if p.Enabled&&(len(p.Hosts)==0||len(p.UserAgents)==0||len(p.Paths)==0){
  return errors.New("enabled compatibility needs hosts, user_agents and paths")
 }
 for _,path:=range p.Paths{if !strings.HasPrefix(path,"/")||strings.ContainsAny(path,"*?\r\n"){return fmt.Errorf("invalid path %q",path)}}
 for _,host:=range p.Hosts{if host==""||strings.ContainsAny(host,"/\r\n"){return fmt.Errorf("invalid host %q",host)}}
 for _,ua:=range p.UserAgents{if ua==""{return errors.New("empty user-agent")}}
 return nil
}
func matches(list []string,v string,fold bool)bool{
 for _,s:=range list{if (fold&&strings.EqualFold(s,v))||(!fold&&s==v){return true}}
 return false
}

type selectedKey struct{}
type closeChain struct{io.Reader;io.Closer}
type closePipe struct{*io.PipeReader;origin io.ReadCloser}
func(p *closePipe)Close()error{_ =p.PipeReader.Close();return p.origin.Close()}
type shim struct{cfg Config;reverse *httputil.ReverseProxy}

func newShim(cfg Config)(*shim,error){
 if err:=cfg.validate();err!=nil{return nil,err}
 upstream,_:=url.Parse(cfg.Upstream)
 s:=&shim{cfg:cfg}
 s.reverse=httputil.NewSingleHostReverseProxy(upstream)
 s.reverse.FlushInterval=-1
 s.reverse.ErrorHandler=func(w http.ResponseWriter,r *http.Request,err error){
  log.Printf("upstream error: %v",err)
  http.Error(w,"upstream unavailable",http.StatusBadGateway)
 }
 s.reverse.ModifyResponse=s.modify
 return s,nil
}
func(s *shim)ServeHTTP(w http.ResponseWriter,r *http.Request){
 p:=s.cfg.Compatibility
 if !p.Enabled||r.Method!="POST"||!matches(p.Paths,r.URL.Path,false)||
 !matches(p.Hosts,r.Host,true)||!matches(p.UserAgents,r.UserAgent(),false)||
 (p.RequireAuthorization&&!strings.HasPrefix(strings.ToLower(r.Header.Get("Authorization")),"bearer "))||
 !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")),"application/json")||
 (r.Header.Get("Content-Encoding")!=""&&r.Header.Get("Content-Encoding")!="identity"){
  s.reverse.ServeHTTP(w,r);return
 }
 prefix,err:=io.ReadAll(io.LimitReader(r.Body,p.MaxRequestBytes+1))
 if err!=nil||int64(len(prefix))>p.MaxRequestBytes{
  r.Body=&closeChain{Reader:io.MultiReader(bytes.NewReader(prefix),r.Body),Closer:r.Body}
  s.reverse.ServeHTTP(w,r);return
 }
 var call struct{Method string `json:"method"`}
 if json.Unmarshal(prefix,&call)==nil&&call.Method=="tools/call"{
  r=r.WithContext(context.WithValue(r.Context(),selectedKey{},true))
 }
 _=r.Body.Close()
 r.Body=io.NopCloser(bytes.NewReader(prefix))
 s.reverse.ServeHTTP(w,r)
}
func(s *shim)modify(resp *http.Response)error{
 if resp.Request.Context().Value(selectedKey{})!=true||resp.StatusCode<200||resp.StatusCode>=300||resp.Body==nil||
 (resp.Header.Get("Content-Encoding")!=""&&resp.Header.Get("Content-Encoding")!="identity"){return nil}
 ct:=strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"),";")[0]))
 switch ct{
 case "application/json":
  limit:=s.cfg.Compatibility.MaxResponseBytes
  body,err:=io.ReadAll(io.LimitReader(resp.Body,limit+1))
  if err!=nil||int64(len(body))>limit{
   resp.Body=&closeChain{Reader:io.MultiReader(bytes.NewReader(body),resp.Body),Closer:resp.Body}
   return nil
  }
  out,changed:=transformRPC(body)
  if changed{
   resp.Body.Close()
   resp.Body=io.NopCloser(bytes.NewReader(out))
   resp.ContentLength=int64(len(out))
   resp.Header.Set("Content-Length",strconv.Itoa(len(out)))
   resp.Header.Del("ETag");resp.Header.Del("Content-MD5")
   resp.Header.Set("Cache-Control","no-store")
  }else{
   resp.Body.Close()
   resp.Body=io.NopCloser(bytes.NewReader(body))
  }
 case "text/event-stream":
  origin:=resp.Body
  reader,writer:=io.Pipe()
  resp.Body=&closePipe{PipeReader:reader,origin:origin}
  resp.ContentLength=-1
  resp.Header.Del("Content-Length");resp.Header.Del("ETag");resp.Header.Del("Content-MD5")
  resp.Header.Set("Cache-Control","no-store")
  go func(){err:=streamEvents(writer,origin,s.cfg.Compatibility.MaxResponseBytes);origin.Close();writer.CloseWithError(err)}()
 }
 return nil
}

// Embedded text resources are already inline. Consolidate them into the first
// text block for clients that verbalize only the first text content item.
func flatten(blocks []json.RawMessage)([]json.RawMessage,bool){
 var embedded []string
 var regular []string
 for _,raw:=range blocks{
  var b struct{
   Type string `json:"type"`
   Text *string `json:"text"`
   Resource *struct{URI string `json:"uri"`;MimeType string `json:"mimeType"`;Text *string `json:"text"`} `json:"resource"`
  }
  if json.Unmarshal(raw,&b)!=nil{continue}
  if b.Type=="text"&&b.Text!=nil{regular=append(regular,*b.Text)}
  if b.Type=="resource"&&b.Resource!=nil&&b.Resource.Text!=nil{
   label:="[Embedded resource"
   if b.Resource.URI!=""{label+=": "+b.Resource.URI}
   if b.Resource.MimeType!=""{label+=" ("+b.Resource.MimeType+")"}
   embedded=append(embedded,label+"]\n"+*b.Resource.Text)
  }
 }
 if len(embedded)==0{return nil,false}
 all:=strings.Join(embedded,"\n\n")
 if len(regular)>0{all+="\n\n[Other tool output]\n"+strings.Join(regular,"\n")}
 replacement,_:=json.Marshal(map[string]string{"type":"text","text":all})
 out:=make([]json.RawMessage,0,len(blocks))
 inserted:=false
 for _,raw:=range blocks{
  var b struct{Type string `json:"type"`;Resource *struct{Text *string `json:"text"`} `json:"resource"`}
  _=json.Unmarshal(raw,&b)
  if b.Type=="text"||(b.Type=="resource"&&b.Resource!=nil&&b.Resource.Text!=nil){
   if !inserted{out=append(out,replacement);inserted=true}
   continue
  }
  out=append(out,raw)
 }
 return out,true
}
func transformRPC(payload []byte)([]byte,bool){
 var rpc map[string]json.RawMessage
 if json.Unmarshal(payload,&rpc)!=nil||rpc==nil||len(rpc["result"])==0{return nil,false}
 var result map[string]json.RawMessage
 if json.Unmarshal(rpc["result"],&result)!=nil||result==nil{return nil,false}
 var content []json.RawMessage
 if json.Unmarshal(result["content"],&content)!=nil{return nil,false}
 replaced,ok:=flatten(content);if !ok{return nil,false}
 result["content"],_=json.Marshal(replaced)
 var structured map[string]json.RawMessage
 if json.Unmarshal(result["structuredContent"],&structured)==nil&&structured!=nil{
  var nested []json.RawMessage
  if json.Unmarshal(structured["content"],&nested)==nil{
   if items,changed:=flatten(nested);changed{
    structured["content"],_=json.Marshal(items)
    result["structuredContent"],_=json.Marshal(structured)
   }
  }
 }
 rpc["result"],_=json.Marshal(result)
 output,err:=json.Marshal(rpc)
 return output,err==nil
}
func transformEvent(frame []byte)([]byte,bool){
 lines:=bytes.SplitAfter(frame,[]byte("\n"))
 var values []string
 first:=-1
 for i,line:=range lines{
  trimmed:=bytes.TrimSuffix(bytes.TrimSuffix(line,[]byte("\n")),[]byte("\r"))
  if !bytes.HasPrefix(trimmed,[]byte("data:")){continue}
  data:=string(trimmed[5:])
  if strings.HasPrefix(data," "){data=data[1:]}
  values=append(values,data)
  if first<0{first=i}
 }
 if first<0{return nil,false}
 changed,ok:=transformRPC([]byte(strings.Join(values,"\n")));if !ok{return nil,false}
 newline:="\n";if bytes.Contains(lines[first],[]byte("\r\n")){newline="\r\n"}
 var out []byte
 for i,line:=range lines{
  if i==first{out=append(out,[]byte("data: "+string(changed)+newline)...)}
  if bytes.HasPrefix(line,[]byte("data:")){continue}
  out=append(out,line...)
 }
 return out,true
}
// A bounded SSE frame processor. Oversized frames stream unchanged rather
// than buffering an unbounded tool result or delaying all subsequent events.
func streamEvents(w io.Writer,r io.Reader,max int64)error{
 reader:=bufio.NewReaderSize(r,64<<10)
 frame:=make([]byte,0,4096)
 passthrough:=false
 for{
  part,err:=reader.ReadSlice('\n')
  if !passthrough&&int64(len(frame)+len(part))>max{
   if _,e:=w.Write(frame);e!=nil{return e}
   frame=frame[:0];passthrough=true
  }
  if passthrough{
   if _,e:=w.Write(part);e!=nil{return e}
  }else{frame=append(frame,part...)}
  if err==nil&&(bytes.Equal(part,[]byte("\n"))||bytes.Equal(part,[]byte("\r\n"))){
   if !passthrough{
    if out,ok:=transformEvent(frame);ok{frame=out}
    if _,e:=w.Write(frame);e!=nil{return e}
   }
   frame=frame[:0];passthrough=false
  }
  if err!=nil{
   if len(frame)>0{if _,e:=w.Write(frame);e!=nil{return e}}
   if err==io.EOF{return nil}
   if err!=bufio.ErrBufferFull{return err}
  }
 }
}
func main(){
 path:=flag.String("config","config.json","configuration JSON path")
 flag.Parse()
 cfg,err:=loadConfig(*path);if err!=nil{log.Fatal(err)}
 proxy,err:=newShim(cfg);if err!=nil{log.Fatal(err)}
 server:=&http.Server{
  Addr:cfg.Listen,Handler:proxy,
  ReadHeaderTimeout:10*time.Second,IdleTimeout:120*time.Second,MaxHeaderBytes:1<<20,
 }
 log.Printf("mcp-compat listening %s -> %s (compatibility=%t)",cfg.Listen,cfg.Upstream,cfg.Compatibility.Enabled)
 if err:=server.ListenAndServe();err!=nil&&err!=http.ErrServerClosed{log.Fatal(err)}
}
