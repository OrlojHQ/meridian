import { useCallback, useEffect, useId, useReducer, useRef, useState, type ReactNode } from "react";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { api, normalizeAPIError } from "../api/client";
import { ConnectionPlanUsage } from "./PlanUsageMeters";
import type { AntigravitySignIn, ChatGptSignIn, CursorSignIn, GrokSignIn, ProviderConnection, ProviderConnectionRequestWritable, ProviderConnectionType } from "../api/generated/types.gen";
// Official Claude mark, unchanged, from https://claude.com/icon.svg.
// It only identifies the sign-in. Anthropic's mark stays its own.
import claudeMark from "../assets/claude-mark.svg";
import { ProviderMark } from "./ui/ProviderMark";
import { RichSelect, type RichSelectOption } from "./ui/RichSelect";
import { Spinner } from "./ui/loading";

const providerLabels:Record<ProviderConnectionType,string>={openai:"OpenAI",anthropic:"Claude",xai:"xAI",grok:"Grok account",cursor:"Cursor","openai-compatible":"OpenAI-compatible endpoint","anthropic-compatible":"Anthropic-compatible endpoint",chatgpt:"ChatGPT plan",antigravity:"Google account (Antigravity)"};
// One line under each provider in the picker, saying how it connects.
const providerDescriptions:Record<ProviderConnectionType,string>={openai:"OpenAI API key",anthropic:"Claude account, API key, or setup token",xai:"xAI API key (Grok Build)",grok:"Sign in so Grok Build uses your Grok / X plan",cursor:"Standalone Cursor account or API key (Grok Build)","openai-compatible":"Your own server, Responses or Chat Completions API","anthropic-compatible":"Your own server, Anthropic Messages API",chatgpt:"Sign in so Codex uses your ChatGPT plan",antigravity:"Sign in with Google for Antigravity CLI"};
// Connections made only by a sign-in ceremony, never by saving a key.
const signInOnly=(provider:ProviderConnectionType)=>provider==="chatgpt"||provider==="grok"||provider==="antigravity";
const isCustom=(provider:ProviderConnectionType)=>provider==="openai-compatible"||provider==="anthropic-compatible";

// Mirrors harnesssetup.ConnectionHarness: capsuled writes provider configuration only for these harnesses.
export const connectableHarnesses=["opencode", "codex", "claude", "pi", "dsh", "agy", "grok"];

// Mirrors harnesssetup.ConnectionSupported; the server enforces the same pairing.
export function connectionSupports(harness:string,item:ProviderConnection){
 switch(harness){
 case "claude": return item.provider==="anthropic"||item.provider==="anthropic-compatible";
 case "codex": return item.provider==="openai"||item.provider==="openai-compatible"||item.provider==="chatgpt";
 case "opencode": case "pi": return item.provider==="openai"||item.provider==="anthropic"||(item.provider==="openai-compatible"&&!!item.defaultModel);
 case "dsh": return isCustom(item.provider)&&!!item.defaultModel;
 // ADR 0062: Antigravity CLI uses only its own Google sign-in profile.
 case "agy": return item.provider==="antigravity";
 // ADR 0072 & 0073: Grok Build uses a Grok account, standalone Cursor account or API key, xAI API key, or custom endpoint with a default model.
 case "grok": return item.provider==="grok"||item.provider==="cursor"||item.provider==="xai"||(isCustom(item.provider)&&!!item.defaultModel);
 default: return !isCustom(item.provider)&&!signInOnly(item.provider);
 }
}

// preferredConnectionId is the connection a new Thread would use. An explicit
// choice wins, then the Project grant, then the profile default when that
// connection can still serve a turn, then the only usable connection. A
// default is a suggestion: the launcher grants it when the operator starts
// the Capsule (ADR 0049). A sign-in that needs to be repeated cannot serve a turn.
export function preferredConnectionId(chosen: string | undefined, grantLoaded: boolean, granted: string | undefined, available: ProviderConnection[], fallback?: string) {
 if (chosen !== undefined) return chosen;
 if (!grantLoaded) return "";
 if (granted) return granted;
 const usable = available.filter(item => !item.needsSignIn);
 if (fallback && usable.some(item => item.id === fallback)) return fallback;
 return usable.length === 1 ? usable[0].id : "";
}

type ConnectionStatus={label:string;tone:"ok"|"warn"|"muted"};

// What the connection is, in words, for the line under its name.
export function connectionKind(item:ProviderConnection){
 switch(item.provider){
 case "anthropic": return item.credentialKind==="oauth"?"Claude account":"Anthropic API key";
 case "chatgpt": return item.account?`ChatGPT plan · ${item.account}`:"ChatGPT plan";
 case "grok": return item.account?`Grok account · ${item.account}`:"Grok account";
 case "cursor": return item.credentialKind==="oauth"?(item.account?`Cursor account · ${item.account}`:"Cursor account"):(item.account?`Cursor API key · ${item.account}`:"Cursor API key");
 case "antigravity": return item.account?`Google account · ${item.account}`:"Google account";
 case "openai": return "OpenAI API key";
 case "xai": return "xAI API key";
 default: return item.baseUrl?`${providerLabels[item.provider]} · ${item.baseUrl}`:providerLabels[item.provider];
 }
}

// Choices for a harness's default connection: none, then each connection with
// its provider's mark and what it is.
export function defaultConnectionOptions(items:ProviderConnection[]):RichSelectOption<string>[]{
 return [{value:"",label:"No default connection"},...items.map(item=>({value:item.id,label:item.name,description:item.needsSignIn?`${connectionKind(item)} · Sign-in expired`:connectionKind(item),icon:<ProviderMark provider={item.provider} size="sm"/>}))];
}

export function connectionStatus(item:ProviderConnection):ConnectionStatus{
 if(item.revoked) return {label:"Revoked",tone:"muted"};
 if(item.needsSignIn) return {label:"Sign-in expired",tone:"warn"};
 if(signInOnly(item.provider)||((item.provider==="anthropic"||item.provider==="cursor")&&item.credentialKind==="oauth")) return {label:"Signed in",tone:"ok"};
 return {label:"Saved",tone:"ok"};
}

// Async sign-in steps can remove or disable the focused control. Only hand
// off to the next step if the user hasn't moved to another control.
function focusIfLost(element: HTMLElement | null) {
 if (document.activeElement === document.body) element?.focus();
}

// ChatGPTSignInPanel runs one Sign in with ChatGPT attempt. The daemon holds
// the PKCE verifier and receives the token; this page only shows OpenAI's
// authorization link and relays the redirected address when the daemon
// cannot catch it itself. It is not a nested form: the provider settings
// form already wraps this panel.
// onDone(true) means the sign-in finished; a cancel calls onDone().
function ChatGPTSignInPanel({connection,autoStart,onDone}:{connection?:ProviderConnection;autoStart?:boolean;onDone:(signedIn?:boolean)=>void}){
 const cache=useQueryClient();
 const starting=useRef(false);
 const start=useMutation({
  mutationFn:()=>api.startChatGPTSignIn(connection?.id),networkMode:"always",gcTime:0,
  onSettled:()=>{starting.current=false;},
 });
 const {mutate}=start;
 const begin=useCallback(()=>{
  // Guard activations before the mutation observer renders its pending state.
  if(starting.current)return;
  starting.current=true;
  mutate();
 },[mutate]);
 useEffect(()=>{if(autoStart)begin();},[autoStart,begin]);
 const signIn=start.data;
 const status=useQuery({
  queryKey:["chatgpt-sign-in",signIn?.id],
  queryFn:({signal})=>api.chatGPTSignIn(signIn!.id,signal),
  // Expired attempts are pruned by the daemon and return not_found.
  enabled:query=>(query.state.data??signIn)?.state==="pending"&&
   (!query.state.error||normalizeAPIError(query.state.error).status!==404),
  refetchInterval:2000,retry:false,gcTime:0,
 });
 const current=status.data??signIn;
 const finished=current?.state==="completed";
 useEffect(()=>{if(finished)void cache.invalidateQueries({queryKey:["provider-connections"]});},[finished,cache]);
 if(!signIn){
  const label=connection?"Sign in to ChatGPT again":"Continue with ChatGPT";
  return <div className="chatgpt-sign-in">
   <button type="button" className="primary-button" disabled={start.isPending} ref={start.isError?focusIfLost:undefined} onClick={begin}>
    {start.isPending?"Starting…":start.isError?"Start again":label}
   </button>
   {start.isError && <p role="alert">{normalizeAPIError(start.error).message}</p>}
  </div>;
 }
 if(finished){
  return <div className="chatgpt-sign-in" role="status"><p>Signed in to ChatGPT. Codex Capsules in Projects you authorize now use your plan without signing in.</p><button type="button" ref={focusIfLost} onClick={()=>onDone(true)}>Done</button></div>;
 }
 const expired=status.isError&&normalizeAPIError(status.error).status===404;
 if(current?.state==="failed"||expired){
  return <div className="chatgpt-sign-in">
   <p role="alert">{expired?"This ChatGPT sign-in expired or is no longer available.":current?.failure||"ChatGPT sign-in did not complete."}</p>
   <div className="connection-form-actions">
    <button type="button" className="primary-button" ref={focusIfLost} onClick={begin}>Start again</button>
    <button type="button" className="secondary" onClick={()=>onDone()}>Cancel</button>
   </div>
  </div>;
 }
 const interrupted=status.isPaused?"You are offline":status.isError?normalizeAPIError(status.error).message:undefined;
 return <ChatGPTCallback key={signIn.id} signIn={signIn} interrupted={interrupted} onCancel={()=>onDone()}/>;
}

// Keep the draft in this attempt's component while polling recovers. A
// terminal status, cancellation or new attempt unmounts it and clears it.
function ChatGPTCallback({signIn,interrupted,onCancel}:{signIn:ChatGptSignIn;interrupted?:string;onCancel:()=>void}){
 const cache=useQueryClient();
 const [callback,setCallback]=useState("");
 const queryKey=["chatgpt-sign-in",signIn.id];
 const complete=useMutation({
  // A pasted callback is for this attempt only; never queue it for reconnect.
  networkMode:"always",
  mutationFn:()=>api.completeChatGPTSignIn(signIn.id,callback),
  onSettled:async result=>{
   await cache.cancelQueries({queryKey});
   if(result)cache.setQueryData(queryKey,result);
   // Bad input can be corrected, but a failed exchange spends the attempt.
   else await cache.invalidateQueries({queryKey});
  },
  gcTime:0,
 });
 if(interrupted){
  return <div className="chatgpt-sign-in">
   <p role="alert">{interrupted}. Meridian will keep checking this ChatGPT sign-in when connected.</p>
   <button type="button" onClick={onCancel}>Cancel</button>
  </div>;
 }
 return <div className="chatgpt-sign-in">
  <p><a ref={focusIfLost} href={signIn.authorizationUrl} target="_blank" rel="noopener noreferrer">Open ChatGPT sign-in</a> and approve Meridian. This page updates when you finish.</p>
  <p>If this page is not on the same computer as <code>meridiand</code>, run <code>meridian harness connect chatgpt</code> there.</p>
  <label>{signIn.listening?"If the page after approving doesn't load, paste its address":"After approving, paste the address of the page that doesn't load"}<input value={callback} maxLength={8192} autoComplete="off" spellCheck={false} placeholder="http://127.0.0.1:1455/auth/callback?code=…" onChange={event=>setCallback(event.target.value)}/></label>
  <button type="button" disabled={!callback.trim()||complete.isPending} onClick={()=>complete.mutate()}>Finish sign-in</button> <button type="button" onClick={onCancel}>Cancel</button>
  {complete.isError && <p role="alert">{normalizeAPIError(complete.error).message}</p>}
 </div>;
}

const grokAccountSettings="https://accounts.x.ai";

// GrokSignInPanel runs one RFC 8628 device-code Sign in with Grok attempt
// (ADR 0072). The daemon keeps the device_code and polls auth.x.ai; this page
// shows SpaceXAI's verification link and user code and polls status until done.
function GrokSignInPanel({connection,autoStart,onDone}:{connection?:ProviderConnection;autoStart?:boolean;onDone:(signedIn?:boolean)=>void}){
 const cache=useQueryClient();
 const [copied,setCopied]=useState(false);
 const start=useMutation({mutationFn:()=>api.startGrokSignIn(connection?.id)});
 const started=useRef(false);
 useEffect(()=>{if(autoStart&&!started.current){started.current=true;start.mutate();}},[autoStart,start]);
 const signIn=start.data;
 const status=useQuery({queryKey:["grok-sign-in",signIn?.id],queryFn:({signal})=>api.grokSignIn(signIn!.id,signal),enabled:!!signIn,refetchInterval:query=>query.state.data?.state==="pending"||!query.state.data?2000:false,gcTime:0});
 const cancel=useMutation({mutationFn:()=>signIn?api.cancelGrokSignIn(signIn.id):Promise.resolve(),onSettled:()=>onDone()});
 const current:GrokSignIn|undefined=status.data??signIn;
 const state=current?.state;
 useEffect(()=>{if(state==="completed")void cache.invalidateQueries({queryKey:["provider-connections"]});},[state,cache]);
 if(!signIn){
  return <div className="grok-sign-in">
   <button type="button" className="primary-button" disabled={start.isPending} onClick={()=>start.mutate()}>{connection?"Sign in to Grok again":"Continue with Grok"}</button>
   {start.isPending && <p role="status" className="antigravity-progress"><Spinner/>Starting Grok sign-in…</p>}
   {start.isError && <p role="alert">{normalizeAPIError(start.error).message}</p>}
  </div>;
 }
 if(state==="completed"){
  return <div className="grok-sign-in" role="status"><p>Signed in as <strong>{current?.account||"your Grok account"}</strong>. Grok Build Capsules in Projects you authorize now use your plan without signing in.</p><button type="button" onClick={()=>onDone(true)}>Done</button></div>;
 }
 if(state==="failed"){
  return <div className="grok-sign-in"><p role="alert">{current?.failure||"Grok sign-in did not complete."}</p><div className="connection-form-actions"><button type="button" className="primary-button" onClick={()=>{start.mutate();}}>Start again</button><button type="button" className="secondary" onClick={()=>onDone()}>Cancel</button></div></div>;
 }
 const link=signIn.verificationUriComplete||signIn.verificationUri;
 const canCopy=typeof navigator!=="undefined"&&typeof navigator.clipboard?.writeText==="function";
 const copyCode=async()=>{
  try{await navigator.clipboard.writeText(signIn.userCode);setCopied(true);}
  catch{setCopied(false);}
 };
 return <div className="grok-sign-in">
  <p><a className="button-link" href={link} target="_blank" rel="noopener noreferrer">Open Grok sign-in</a> and confirm code <code className="grok-user-code">{signIn.userCode}</code>.{canCopy && <> <button type="button" className="secondary" onClick={()=>void copyCode()}>{copied?"Copied":"Copy code"}</button></>}</p>
  <p role="status" className="antigravity-progress"><Spinner/>Waiting for Grok sign-in…</p>
  <div className="connection-form-actions">
   <button type="button" className="secondary" disabled={cancel.isPending} onClick={()=>cancel.mutate()}>Cancel</button>
  </div>
 </div>;
}

const cursorDashboardSettings="https://cursor.com/dashboard";

// CursorSignInPanel runs one standalone Sign in with Cursor PKCE browser poll
// attempt (ADR 0073). The daemon holds the PKCE verifier and polls
// api2.cursor.sh; this page opens Cursor's loginDeepControl link and polls
// status until done. Never triggers xAI/Grok account unification.
function CursorSignInPanel({connection,autoStart,secondaryAction,onDone}:{connection?:ProviderConnection;autoStart?:boolean;secondaryAction?:ReactNode;onDone:(signedIn?:boolean)=>void}){
 const cache=useQueryClient();
 const start=useMutation({mutationFn:()=>api.startCursorSignIn(connection?.id)});
 const started=useRef(false);
 useEffect(()=>{if(autoStart&&!started.current){started.current=true;start.mutate();}},[autoStart,start]);
 const signIn=start.data;
 const status=useQuery({queryKey:["cursor-sign-in",signIn?.id],queryFn:({signal})=>api.cursorSignIn(signIn!.id,signal),enabled:!!signIn,refetchInterval:query=>query.state.data?.state==="pending"||!query.state.data?2000:false,gcTime:0});
 const cancel=useMutation({mutationFn:()=>signIn?api.cancelCursorSignIn(signIn.id):Promise.resolve(),onSettled:()=>onDone()});
 const current:CursorSignIn|undefined=status.data??signIn;
 const state=current?.state;
 const loginLink=useRef<HTMLAnchorElement>(null);
 useEffect(()=>{if(state==="pending")loginLink.current?.focus();},[state]);
 useEffect(()=>{if(state==="completed")void cache.invalidateQueries({queryKey:["provider-connections"]});},[state,cache]);
 if(!signIn){
  return <div className="cursor-sign-in">
   <div className="connection-form-actions">
    <button type="button" className="primary-button" disabled={start.isPending} onClick={()=>start.mutate()}>{connection?"Sign in to Cursor again":"Continue with Cursor"}</button>
    {secondaryAction}
   </div>
   {start.isPending && <p role="status" className="antigravity-progress"><Spinner/>Starting Cursor sign-in…</p>}
   {start.isError && <p role="alert">{normalizeAPIError(start.error).message}</p>}
  </div>;
 }
 if(state==="completed"){
  return <div className="cursor-sign-in" role="status"><p>Signed in as <strong>{current?.account||"your Cursor account"}</strong>. Grok Build Capsules in Projects you authorize now use your standalone Cursor plan without unifying it with Grok.</p><button type="button" onClick={()=>onDone(true)}>Done</button></div>;
 }
 if(state==="failed"){
  return <div className="cursor-sign-in"><p role="alert">{current?.failure||"Cursor sign-in did not complete."}</p><div className="connection-form-actions"><button type="button" className="primary-button" onClick={()=>{start.mutate();}}>Start again</button><button type="button" className="secondary" onClick={()=>onDone()}>Cancel</button></div></div>;
 }
 return <div className="cursor-sign-in">
  <div className="connection-form-actions">
   <a ref={loginLink} className="button-link primary-button" href={signIn.authorizationUrl} target="_blank" rel="noopener noreferrer">Open Cursor sign-in</a>
   <button type="button" className="secondary" disabled={cancel.isPending} onClick={()=>cancel.mutate()}>Cancel</button>
  </div>
  <p className="antigravity-fineprint">Approve Meridian in your browser. This page updates automatically.</p>
  <p role="status" className="antigravity-progress"><Spinner/>Waiting for Cursor sign-in…</p>
 </div>;
}

// Google's page for third-party access to the account. Removing Antigravity
// there revokes the sign-in everywhere, including copies in running Capsules.
const googleAccountAccess="https://myaccount.google.com/connections";

// googleCode returns the authorization code in text copied from Google's
// Antigravity page: the code itself, or that page's address. Anything else
// returns undefined, so a wrong clipboard never uses up the attempt.
export function googleCode(text:string):string|undefined{
 const value=text.trim();
 if(value.length>2048)return undefined;
 if(/^4\/[0-9A-Za-z_-]{10,}$/.test(value))return value;
 try{
  const url=new URL(value);
  const code=url.searchParams.get("code");
  if(url.protocol==="https:"&&url.host==="antigravity.google"&&url.pathname==="/oauth-callback"&&code&&/^4\/[0-9A-Za-z_-]{10,}$/.test(code))return code;
 }catch{/* not an address */}
 return undefined;
}

// Reading the clipboard needs a secure context, such as 127.0.0.1 or HTTPS.
const clipboardReadable=()=>typeof navigator!=="undefined"&&typeof navigator.clipboard?.readText==="function";

// AntigravitySignInPanel runs one Sign in with Google attempt (ADR 0062). The
// daemon starts a sign-in Capsule that runs only agy's own login; this page
// shows the link agy printed and relays the code Google's page shows. The
// sign-in itself never reaches the browser.
function AntigravitySignInPanel({connection,onDone}:{connection?:ProviderConnection;onDone:(signedIn?:boolean)=>void}){
 const cache=useQueryClient();
 const [understood,setUnderstood]=useState(false);
 const [code,setCode]=useState("");
 const [pasteError,setPasteError]=useState("");
 const codeId=useId();
 const start=useMutation({mutationFn:()=>api.startAntigravitySignIn(connection?.id)});
 const signIn=start.data;
 const status=useQuery({queryKey:["antigravity-sign-in",signIn?.id],queryFn:({signal})=>api.antigravitySignIn(signIn!.id,signal),enabled:!!signIn,refetchInterval:query=>{const state=query.state.data?.state??signIn?.state;return state==="starting"||state==="completing"?1000:state==="awaiting_code"?3000:false;},gcTime:0});
 const send=useMutation({mutationFn:(value:string)=>api.sendAntigravitySignInCode(signIn!.id,value),onSuccess:()=>{setCode("");return cache.invalidateQueries({queryKey:["antigravity-sign-in",signIn?.id]});}});
 const cancel=useMutation({mutationFn:()=>signIn?api.cancelAntigravitySignIn(signIn.id):Promise.resolve(),onSettled:()=>onDone()});
 const current:AntigravitySignIn|undefined=send.data&&(!status.data||status.data.state==="awaiting_code"||status.data.state==="completing")?send.data:status.data??signIn;
 const state=current?.state;
 const canStart=Boolean(connection)||understood;
 useEffect(()=>{if(state==="completed")void cache.invalidateQueries({queryKey:["provider-connections"]});},[state,cache]);
 if(!signIn){
  return <div className="antigravity-sign-in">
   {!connection && <>
    <p>Sign in once so Antigravity CLI starts signed in to your Google AI plan in every <code>agy</code> Capsule, for terminals and Threads.</p>
    <div className="antigravity-warning" role="note">
     <strong>Your Google sign-in goes into each agy Capsule.</strong>
     <p>Google's terms don't allow Meridian to hold the sign-in for agy, so Meridian keeps agy's own sign-in encrypted and copies it into each <code>agy</code> Capsule of a Project you authorize. Code running there can read it. It includes access to your Google Cloud projects, and it works until you remove Antigravity's access in your Google Account. Use a Google account set aside for this, and authorize only Projects whose code you trust.</p>
    </div>
    <label className="checkbox-label"><input type="checkbox" checked={understood} onChange={event=>setUnderstood(event.target.checked)}/>I understand that agy Capsules receive this sign-in</label>
   </>}
   <button type="button" className="primary-button" disabled={!canStart||start.isPending} onClick={()=>start.mutate()}>{connection?"Sign in to Google again":"Sign in with Google"}</button>
   {start.isPending && <p role="status" className="antigravity-progress"><Spinner/>Starting sign-in…</p>}
   {start.isError && <p role="alert">{normalizeAPIError(start.error).message}</p>}
  </div>;
 }
 if(state==="completed"){
  return <div className="antigravity-sign-in" role="status"><p>Signed in as <strong>{current?.account||"your Google account"}</strong>. <code>agy</code> Capsules in Projects you authorize now start signed in.</p><button type="button" onClick={()=>onDone(true)}>Done</button></div>;
 }
 if(state==="failed"){
  return <div className="antigravity-sign-in"><p role="alert">{current?.failure||"Google sign-in did not complete."}</p><div className="connection-form-actions"><button type="button" className="primary-button" onClick={()=>{send.reset();start.mutate();}}>Start again</button><button type="button" className="secondary" onClick={()=>onDone()}>Cancel</button></div></div>;
 }
 if(state==="starting"||!current?.authorizationUrl){
  return <div className="antigravity-sign-in"><p role="status" className="antigravity-progress"><Spinner/>Starting a sign-in Capsule. It runs only Antigravity CLI's own Google sign-in, with no repository or secrets.</p><button type="button" className="secondary" disabled={cancel.isPending} onClick={()=>cancel.mutate()}>Cancel</button></div>;
 }
 const completing=state==="completing"||send.isPending;
 // One click after Google's Copy button: read the clipboard only on this
 // click, and finish only when it holds a Google code.
 const pasteAndFinish=async()=>{
  setPasteError("");
  let text:string;
  try{text=await navigator.clipboard.readText();}
  catch{setPasteError("Meridian couldn't read the clipboard. Paste the code into the field instead.");return;}
  const found=googleCode(text);
  if(!found){setPasteError("The clipboard doesn't hold the code. Click Copy to Clipboard on Google's page, then try again.");return;}
  setCode(found);send.mutate(found);
 };
 return <div className="antigravity-sign-in">
  <ol className="antigravity-steps">
   <li><a className="button-link" href={current.authorizationUrl} target="_blank" rel="noopener noreferrer">Open Google sign-in</a></li>
   <li>Sign in and allow Antigravity. Google then shows a code on an Antigravity page. Click Copy to Clipboard there.</li>
   <li>
    <label htmlFor={codeId}>Paste that code here</label>
    <div className="antigravity-code-row">
     <input id={codeId} type="password" autoComplete="off" spellCheck={false} value={code} maxLength={2048} disabled={completing} onChange={event=>{setCode(event.target.value);setPasteError("");}}/>
     {clipboardReadable() && <button type="button" className="secondary" disabled={completing} onClick={()=>void pasteAndFinish()}>Paste from clipboard</button>}
    </div>
    {pasteError && <p role="alert" className="antigravity-paste-error">{pasteError}</p>}
   </li>
  </ol>
  {completing && <p role="status" className="antigravity-progress"><Spinner/>Checking the sign-in…</p>}
  <div className="connection-form-actions">
   <button type="button" className="primary-button" disabled={!code.trim()||completing} onClick={()=>send.mutate(code.trim())}>Finish sign-in</button>
   <button type="button" className="secondary" disabled={cancel.isPending} onClick={()=>cancel.mutate()}>Cancel</button>
  </div>
  {send.isError && <p role="alert">{normalizeAPIError(send.error).message}</p>}
  <p className="antigravity-fineprint">Meridian passes the code to agy and doesn't keep it.</p>
 </div>;
}

type ConnectionFormState = {
 provider: ProviderConnectionType;
 name: string;
 key: string;
 editing?: ProviderConnection;
 baseUrl: string;
 model: string;
 catalog: { id: string; name: string }[];
 modelRequest?: symbol;
 modelError: string;
 privateHttp: boolean;
 loginKind: "api_key" | "oauth";
 fallback: boolean;
};

const initialConnectionFormState: ConnectionFormState = {
 provider: "openai",
 name: "",
 key: "",
 baseUrl: "",
 model: "",
 catalog: [],
 modelError: "",
 privateHttp: false,
 loginKind: "api_key",
 fallback: false,
};

type ConnectionFormAction =
 | { type: "selectProvider"; provider: ProviderConnectionType }
 | { type: "setName"; value: string }
 | { type: "setKey"; value: string }
 | { type: "setBaseUrl"; value: string }
 | { type: "setModel"; value: string }
 | { type: "setPrivateHttp"; value: boolean }
 | { type: "setLoginKind"; value: "api_key" | "oauth" }
 | { type: "setFallback"; value: boolean; clearKey?: boolean }
 | { type: "reset"; ifEditing?: string }
 | { type: "startEditing"; item: ProviderConnection }
 | { type: "loadModelsStart"; request: symbol }
 | { type: "loadModelsSuccess"; request: symbol; catalog: { id: string; name: string }[]; model: string }
 | { type: "loadModelsError"; request: symbol; error: string };

function connectionFormReducer(
 state: ConnectionFormState,
 action: ConnectionFormAction,
): ConnectionFormState {
 switch (action.type) {
  case "selectProvider":
   return { ...initialConnectionFormState, provider: action.provider };
  case "setName":
   return { ...state, name: action.value };
  case "setKey":
   return { ...state, key: action.value };
  case "setBaseUrl":
   return { ...state, baseUrl: action.value, catalog: [], model: "", modelRequest: undefined, modelError: "" };
  case "setModel":
   return { ...state, model: action.value };
  case "setPrivateHttp":
   return { ...state, privateHttp: action.value };
  case "setLoginKind":
   return { ...state, loginKind: action.value, key: "" };
  case "setFallback":
   return { ...state, fallback: action.value, ...(action.clearKey ? { key: "" } : {}) };
  case "reset":
   if (action.ifEditing !== undefined && state.editing?.id !== action.ifEditing) return state;
   return { ...initialConnectionFormState, provider: state.provider };
  case "startEditing":
   return {
    ...initialConnectionFormState,
    editing: action.item,
    provider: action.item.provider,
    name: action.item.name,
    key: "",
    baseUrl: action.item.baseUrl ?? "",
    model: action.item.defaultModel ?? "",
    privateHttp: !!action.item.allowPrivateHttp,
    loginKind: action.item.credentialKind === "oauth" ? "oauth" : "api_key",
    fallback: action.item.provider === "anthropic" || action.item.provider === "cursor",
   };
  case "loadModelsStart":
   return { ...state, modelRequest: action.request, modelError: "" };
  case "loadModelsSuccess":
   if (state.modelRequest !== action.request) return state;
   return { ...state, modelRequest: undefined, catalog: action.catalog, model: action.model };
  case "loadModelsError":
   if (state.modelRequest !== action.request) return state;
   return { ...state, modelRequest: undefined, modelError: action.error };
 }
}

type ClaudeSignInState = {
 starting: boolean;
 finishing: boolean;
 message: string;
 continueURL: string;
 active?: { id: string; manual: boolean };
 wantCode: boolean;
 code: string;
};

const initialClaudeSignInState: ClaudeSignInState = {
 starting: false,
 finishing: false,
 message: "",
 continueURL: "",
 wantCode: false,
 code: "",
};

type ClaudeSignInAction =
 | { type: "reset" }
 | { type: "start" }
 | { type: "started"; active: { id: string; manual: boolean }; continueURL?: string }
 | { type: "startDone" }
 | { type: "error"; message: string }
 | { type: "settled"; message: string }
 | { type: "setWantCode"; value: boolean }
 | { type: "setCode"; value: string }
 | { type: "finishStart" }
 | { type: "finishSettled"; message: string }
 | { type: "finishDone" };

function claudeSignInReducer(
 state: ClaudeSignInState,
 action: ClaudeSignInAction,
): ClaudeSignInState {
 switch (action.type) {
  case "reset":
   return initialClaudeSignInState;
  case "start":
   return { ...initialClaudeSignInState, starting: true };
  case "started":
   return {
    ...state,
    active: action.active,
    ...(action.continueURL !== undefined ? { continueURL: action.continueURL } : {}),
   };
  case "startDone":
   return { ...state, starting: false };
  case "error":
   return { ...state, message: action.message };
  case "settled":
   return {
    ...state,
    continueURL: "",
    active: undefined,
    wantCode: false,
    code: "",
    message: action.message,
   };
  case "setWantCode":
   return { ...state, wantCode: action.value };
  case "setCode":
   return { ...state, code: action.value };
  case "finishStart":
   return { ...state, code: "", finishing: true, message: "" };
  case "finishSettled":
   return {
    ...state,
    active: undefined,
    wantCode: false,
    continueURL: "",
    message: action.message,
   };
  case "finishDone":
   return { ...state, finishing: false };
 }
}

export function ProviderConnections({ embedded = false }: { embedded?: boolean } = {}){
 const cache=useQueryClient();const connections=useQuery({queryKey:["provider-connections"],queryFn:api.providerConnections});
 const providerLabelId=useId();
 const [form,dispatchForm]=useReducer(connectionFormReducer,initialConnectionFormState);
 const [claudeLogin,dispatchClaude]=useReducer(claudeSignInReducer,initialClaudeSignInState);
 const {provider,name,key,editing,baseUrl,model,catalog,modelError,privateHttp,loginKind,fallback}=form;
 const loadingModels=!!form.modelRequest;
 const {starting,finishing,message,continueURL,active,wantCode,code}=claudeLogin;
 const [reauthorizing,setReauthorizing]=useState<string>();const [removing,setRemoving]=useState<string>();
 const [attempts,setAttempts]=useState({chatgpt:0,grok:0,cursor:0,google:0});
 // signedIn is set once a sign-in from the add form finishes, so the form
 // offers another account instead of opening the same sign-in again.
 const [signedIn,setSignedIn]=useState(false);
 const anotherAccount=<div className="connection-form-actions"><button type="button" className="secondary" onClick={()=>setSignedIn(false)}>Sign in with another account</button></div>;
 const completeSignIn=(kind:keyof typeof attempts,done?:boolean)=>{
  setAttempts(current=>({...current,[kind]:current[kind]+1}));
  setSignedIn(!!done);
  document.getElementById(providerLabelId)?.parentElement?.querySelector<HTMLElement>('[role="combobox"]')?.focus();
 };
 const polls=useRef(0);
 const popupRef=useRef<Window|null>(null);
 function stopClaude(){
  polls.current++;
  popupRef.current?.close();
  popupRef.current=null;
 }
 useEffect(()=>stopClaude,[]);
 const busy=starting||finishing;
 const gatewayEnabled=!!connections.data?.enabled;
 const canAdd=gatewayEnabled||!!connections.data?.antigravityAvailable;
 const activeProvider:ProviderConnectionType=!gatewayEnabled&&connections.data?.antigravityAvailable&&!editing?"antigravity":provider;
 const custom=isCustom(activeProvider);const claude=activeProvider==="anthropic";const chatgpt=activeProvider==="chatgpt";const grok=activeProvider==="grok";const cursor=activeProvider==="cursor";const antigravity=activeProvider==="antigravity";const privateHttpAllowed=!!connections.data?.privateHttpAllowed;
 function changeForm(action:ConnectionFormAction){
  stopClaude();
  dispatchClaude({type:"reset"});
  setSignedIn(false);
  save.reset();
  dispatchForm(action);
 }
 const reset=()=>changeForm({type:"reset"});
 async function loadModels(){
  const request=Symbol();
  dispatchForm({type:"loadModelsStart",request});
  try{
   const list=await api.listEndpointModels({provider,baseUrl,apiKey:key,allowPrivateHttp:privateHttp,...(editing?{connectionId:editing.id}:{})});
   const models=list.models??[];
   const suggested=list.suggested&&models.some(item=>item.id===list.suggested)?list.suggested:models[0]?.id??"";
   dispatchForm({type:"loadModelsSuccess",request,catalog:models,model:suggested});
  }catch(error){dispatchForm({type:"loadModelsError",request,error:normalizeAPIError(error).message});}
 }
 const save=useMutation({
  mutationFn:({body,id}:{body:ProviderConnectionRequestWritable,id?:string})=>api.saveProviderConnection(body,id),
  onSuccess:item=>{
   if(item.revoked)dispatchForm({type:"reset",ifEditing:item.id});
   return cache.invalidateQueries({queryKey:["provider-connections"]});
  },
 });
 const remove=useMutation({mutationFn:(id:string)=>api.deleteProviderConnection(id),onSuccess:()=>{setRemoving(undefined);return cache.invalidateQueries({queryKey:["provider-connections"]});}});
 const keptEfforts=editing?.reasoningEfforts?.length?(editing.defaultModel===model?editing.reasoningEfforts:[]):undefined;
 const body=():ProviderConnectionRequestWritable=>({name:name||(custom?providerLabels[provider]:claude?"Claude":cursor?"Cursor":provider==="xai"?"xAI API":`${provider} API`),provider,apiKey:key,expectedResourceVersion:editing?.resourceVersion??0,...(claude&&loginKind==="oauth"?{credentialKind:"oauth"}:{}),...(custom?{baseUrl,defaultModel:model||undefined,allowPrivateHttp:privateHttp,...(keptEfforts?{reasoningEfforts:keptEfforts}:{})}:{})});
 async function signIn(connectionId?:string){
  if(connectionId)changeForm({type:"selectProvider",provider:"anthropic"});
  const generation=++polls.current;
  popupRef.current?.close();
  const popup=window.open("about:blank","meridian-claude-login","popup,width=520,height=760");
  popupRef.current=popup;
  dispatchClaude({type:"start"});
  let started;
  try{
   started=await api.beginClaudeLogin(connectionId?{connectionId}:{});
  }catch(error){
   if(generation!==polls.current)return;
   popup?.close();
   if(popupRef.current===popup)popupRef.current=null;
   dispatchClaude({type:"error",message:normalizeAPIError(error).message});
   return;
  }finally{
   if(generation===polls.current)dispatchClaude({type:"startDone"});
  }
  if(generation!==polls.current)return;
  let fallbackUrl:string|undefined;
  if(popup&&!popup.closed)popup.location.href=started.authorizeUrl;
  else fallbackUrl=started.authorizeUrl;
  dispatchClaude({type:"started",active:{id:started.loginId,manual:started.manual},continueURL:fallbackUrl});
  if(started.manual)return;
  try{
   const deadline=Date.now()+10*60*1000;
   while(Date.now()<deadline&&generation===polls.current){
    const status=await api.getClaudeLogin(started.loginId);
    if(generation!==polls.current)return;
    if(status.status==="complete"){
     popup?.close();if(popupRef.current===popup)popupRef.current=null;
     dispatchClaude({type:"settled",message:"Signed in. Meridian stored the login encrypted and will not show it."});
     await cache.invalidateQueries({queryKey:["provider-connections"]});
     return;
    }
    if(status.status==="failed"){
     dispatchClaude({type:"settled",message:"Claude sign-in failed. Try again."});
     return;
    }
    await new Promise(resolve=>setTimeout(resolve,1000));
   }
   if(generation===polls.current){
    dispatchClaude({type:"settled",message:"Claude sign-in expired. Try again."});
   }
  }catch(error){if(generation===polls.current)dispatchClaude({type:"error",message:normalizeAPIError(error).message});}
 }
 async function finish(){
  if(!active||finishing)return;
  const loginId=active.id;
  const value=code.trim();
  if(!value)return;
  const generation=++polls.current;
  dispatchClaude({type:"finishStart"});
  try{
   await api.finishClaudeLogin(loginId,value);
   if(generation!==polls.current)return;
   popupRef.current?.close();popupRef.current=null;
   dispatchClaude({type:"finishSettled",message:"Signed in. Meridian stored the login encrypted and will not show it."});
   await cache.invalidateQueries({queryKey:["provider-connections"]});
  }catch(error){
   if(generation!==polls.current)return;
   // The daemon spends a sign-in on its first exchange, so a retry needs a
   // new one. Drop the code form instead of inviting another paste.
   popupRef.current?.close();popupRef.current=null;
   dispatchClaude({type:"finishSettled",message:normalizeAPIError(error).message});
  }
  finally{if(generation===polls.current)dispatchClaude({type:"finishDone"});}
 }
 const savedKind=loginKind==="oauth"?"setup token":"API key";
 const items=connections.data?.items??[];
 const startEditing=(item:ProviderConnection)=>changeForm({type:"startEditing",item});
 const revoke=(item:ProviderConnection)=>save.mutate({id:item.id,body:{provider:item.provider,name:item.name,apiKey:"",expectedResourceVersion:item.resourceVersion,revoked:true}});
 const signInProviders=["ChatGPT","Claude",...(connections.data?.grokAvailable?["Grok"]:[]),...(connections.data?.cursorAvailable?["Cursor"]:[]),...(connections.data?.antigravityAvailable?["Google"]:[])];
 const signInLede=signInProviders.length<=2?signInProviders.join(" or "):`${signInProviders.slice(0,-1).join(", ")}, or ${signInProviders[signInProviders.length-1]}`;
 return <section className={embedded ? "settings-embedded provider-connections" : "panel provider-connections"} id="provider-connections">{embedded ? null : <><h2>Provider connections</h2><p className="provider-connections-lede">Sign in with {signInLede}, or connect an API key or a self-hosted model server such as vLLM, Ollama, or a LiteLLM proxy, once. Then authorize it for each Project.</p></>}
 {connections.isPending && <p role="status">Loading connections…</p>}
 {connections.isError && <p role="alert">{normalizeAPIError(connections.error).message}</p>}
 {connections.data && !connections.data.enabled && <p>Reusable connections need the provider gateway, which is off on this installation. On Docker, meridiand starts it on its own unless the engine is remote or rootless; the daemon log says why it did not. Otherwise ask the installation administrator to set --provider-gateway-listen or --provider-gateway-url.</p>}
 {items.length>0 && <ul className="connection-list" aria-label="Saved connections">{items.map(item=>{
  const status=connectionStatus(item);
  const details=[item.defaultModel,item.reasoningEfforts?.length?`effort ${item.reasoningEfforts.join("/")}`:""].filter(Boolean).join(" · ");
  return <li key={item.id} className={`connection-row${item.revoked?" revoked":""}`}>
   <ProviderMark provider={item.provider}/>
   <div className="connection-main">
    <div className="connection-title"><strong>{item.name}</strong><span className={`connection-status ${status.tone}`}>{status.label}</span></div>
    <p className="connection-meta">{connectionKind(item)}</p>
    {details && <p className="connection-meta">{details}</p>}
    <ConnectionPlanUsage connection={item}/>
    {item.provider==="chatgpt" && item.revoked && item.revocationUnconfirmed && <p role="note" className="connection-note">OpenAI did not confirm the sign-out. Disconnect Meridian in ChatGPT's settings to be sure.</p>}
    {item.provider==="grok" && item.revoked && item.revocationUnconfirmed && <p role="note" className="connection-note">Grok did not confirm the sign-out. Revoke Meridian in <a href={grokAccountSettings} target="_blank" rel="noopener noreferrer">your xAI account settings</a> to be sure.</p>}
    {item.provider==="antigravity" && !item.revoked && <p role="note" className="connection-note"><code>agy</code> Capsules in authorized Projects receive this sign-in, and running ones keep it after you sign out. <a href={googleAccountAccess} target="_blank" rel="noopener noreferrer">Remove Antigravity's access in your Google Account</a> to end it everywhere.</p>}
    {item.revoked && (removing===item.id ? <div className="connection-actions" role="group" aria-label={`Remove ${item.name}`}>
     <span>Remove {item.name}?</span>
     <button type="button" className="connection-action danger" disabled={remove.isPending} onClick={()=>remove.mutate(item.id)}>Remove</button>
     <button type="button" className="connection-action" onClick={()=>setRemoving(undefined)}>Keep</button>
     {remove.isError && <p role="alert">{normalizeAPIError(remove.error).message}</p>}
    </div> : <div className="connection-actions">
     <button type="button" className="connection-action danger" onClick={()=>setRemoving(item.id)}>Remove</button>
    </div>)}
    {item.provider==="chatgpt" && !item.revoked && reauthorizing===item.id ? <ChatGPTSignInPanel connection={item} autoStart onDone={()=>setReauthorizing(undefined)}/> : item.provider==="grok" && !item.revoked && reauthorizing===item.id ? <GrokSignInPanel connection={item} autoStart onDone={()=>setReauthorizing(undefined)}/> : item.provider==="cursor" && !item.revoked && reauthorizing===item.id ? <CursorSignInPanel connection={item} autoStart onDone={()=>setReauthorizing(undefined)}/> : item.provider==="antigravity" && !item.revoked && reauthorizing===item.id ? <AntigravitySignInPanel connection={item} onDone={()=>setReauthorizing(undefined)}/> : !item.revoked && <div className="connection-actions">
     {signInOnly(item.provider) ? <>
      <button type="button" className="connection-action" onClick={()=>setReauthorizing(item.id)}>{item.needsSignIn||item.provider==="antigravity"?"Sign in again":"Reconnect"}</button>
      <button type="button" className="connection-action danger" disabled={save.isPending} onClick={()=>revoke(item)}>Sign out</button>
     </> : <>
      {item.provider==="anthropic" && <button type="button" className="connection-action" disabled={busy} onClick={()=>void signIn(item.id)}>Sign in again</button>}
      {item.provider==="cursor" && connections.data?.cursorAvailable && <button type="button" className="connection-action" onClick={()=>setReauthorizing(item.id)}>Sign in again</button>}
      <button type="button" className="connection-action" onClick={()=>startEditing(item)}>{item.provider==="anthropic"?"Replace login":item.provider==="cursor"?"Replace key":"Reconnect"}</button>
      <button type="button" className="connection-action danger" disabled={save.isPending} onClick={()=>revoke(item)}>{item.provider==="anthropic"?"Clear login":item.provider==="cursor"&&item.credentialKind==="oauth"?"Sign out":"Revoke"}</button>
     </>}
    </div>}
   </div>
  </li>;
 })}</ul>}
 {canAdd && <form className="connection-form" onSubmit={event=>{event.preventDefault();if(chatgpt||grok||antigravity||((claude||cursor)&&!fallback))return;if(!custom&&!key)return;save.mutate({id:editing?.id,body:body()},{onSuccess:reset});}}>
 <h3>{editing?`Update ${editing.name}`:items.length>0?"Add another connection":"Add a connection"}</h3>
 <div className="connection-form-field rich-select-field"><span id={providerLabelId}>Provider</span><RichSelect labelledBy={providerLabelId} value={activeProvider} disabled={!!editing} onChange={value=>changeForm({type:"selectProvider",provider:value})} options={(Object.keys(providerLabels) as ProviderConnectionType[]).filter(value=>(gatewayEnabled||value==="antigravity"||value===activeProvider)&&(value!=="antigravity"||connections.data?.antigravityAvailable||activeProvider==="antigravity")).map(value=>({value,label:providerLabels[value],description:providerDescriptions[value],icon:<ProviderMark provider={value} size="sm"/>}))}/></div>
 {!chatgpt && !grok && !cursor && !antigravity && (!claude||fallback) && <label>Connection name<input value={name} maxLength={128} onChange={event=>dispatchForm({type:"setName",value:event.target.value})}/></label>}
 {custom && <>
 <p>{activeProvider==="openai-compatible"?"Codex, OpenCode, Pi, DeepSeek Harness, and Grok Build use this endpoint. Codex needs the Responses API (/v1/responses); the others use Chat Completions and need a default model.":"Claude Code, DeepSeek Harness, and Grok Build use this endpoint through the Anthropic Messages API."} Meridian sends requests from the server; Capsules never see this address or key.</p>
 <label>Base URL<input value={baseUrl} required maxLength={2048} placeholder={privateHttp?"http://192.168.1.20:8000":"https://models.example.com"} onChange={event=>dispatchForm({type:"setBaseUrl",value:event.target.value})}/></label>
 {activeProvider==="openai-compatible" ? <>
  <div className="connection-form-actions">
   <button type="button" disabled={!baseUrl||loadingModels} onClick={()=>void loadModels()}>{loadingModels?"Loading models…":"Load models"}</button>
  </div>
  {modelError && <p role="alert">{modelError}</p>}
  {catalog.length>0 && <label>Default model<select value={model} required onChange={event=>dispatchForm({type:"setModel",value:event.target.value})}>{catalog.map(item=><option key={item.id} value={item.id}>{item.name}</option>)}</select></label>}
 </> : <label>Default model<input value={model} maxLength={256} placeholder="model-id" onChange={event=>dispatchForm({type:"setModel",value:event.target.value})}/></label>}
 {privateHttpAllowed && <label className="checkbox-label"><input type="checkbox" checked={privateHttp} onChange={event=>dispatchForm({type:"setPrivateHttp",value:event.target.checked})}/>Use plain HTTP to a private-network server</label>}
 {privateHttp && <p role="note">Plain HTTP sends prompts, code, and any API key unencrypted between Meridian and the model server. Use it only on a network you trust, such as a LAN or tailnet. Meridian connects only to loopback and private addresses in this mode.</p>}
 </>}
 {chatgpt && (signedIn ? anotherAccount : <div className="chatgpt-sign-in">
 <p>Sign in once so Codex uses your ChatGPT plan in every Capsule, for terminals and Threads. Meridian keeps the login encrypted on this installation and gives Capsules only a short-lived gateway token. Use this only on a Meridian you alone control, and don't share it with other people.</p>
 {connections.data?.chatgptAvailable ? <ChatGPTSignInPanel key={attempts.chatgpt} onDone={done=>completeSignIn("chatgpt",done)}/> : <p>Sign in with ChatGPT is unavailable on this installation.</p>}
 </div>)}
 {grok && (signedIn ? anotherAccount : <div className="grok-sign-in">
 <p>Sign in once so Grok Build uses your Grok / X plan in every Capsule, for terminals and Threads. Meridian keeps the rotating refresh token encrypted on this installation and gives Capsules only a short-lived gateway lease.</p>
 {connections.data?.grokAvailable ? <GrokSignInPanel key={attempts.grok} onDone={done=>completeSignIn("grok",done)}/> : <p>Sign in with Grok is unavailable on this installation.</p>}
 </div>)}
 {cursor && (signedIn ? anotherAccount : <div className="cursor-sign-in">
 <p>Connect your standalone Cursor account so Grok Build uses your Cursor plan and full model catalog in every Capsule, for terminals and Threads.</p>
 <div className="cursor-standalone-note" role="note">
  <strong>Stays separate from xAI / Grok.</strong>
  <p>Meridian signs in directly to Cursor and blocks account-unification calls, so your standalone Cursor subscription is never unified. Credentials stay encrypted on this installation and Capsules receive only a short-lived gateway lease.</p>
 </div>
 {!editing && !fallback && (connections.data?.cursorAvailable ? <CursorSignInPanel key={attempts.cursor} secondaryAction={<button type="button" className="secondary" onClick={()=>dispatchForm({type:"setFallback",value:true})}>Use a Cursor API key instead</button>} onDone={done=>completeSignIn("cursor",done)}/> : <div className="cursor-sign-in"><p>Browser sign-in with Cursor is unavailable on this installation.</p><button type="button" className="secondary" onClick={()=>dispatchForm({type:"setFallback",value:true})}>Use a Cursor API key instead</button></div>)}
 {fallback && <div className="cursor-key-fallback">
  <label>Connection name<input value={name} maxLength={128} placeholder="Cursor" onChange={event=>dispatchForm({type:"setName",value:event.target.value})}/></label>
  <label>Cursor API key<input type="password" autoComplete="off" value={key} maxLength={4096} placeholder="key_…" onChange={event=>dispatchForm({type:"setKey",value:event.target.value})}/></label>
  <p className="antigravity-fineprint">Create a User API key in <a href={cursorDashboardSettings} target="_blank" rel="noopener noreferrer">Cursor Dashboard</a> under Integrations. Meridian exchanges it on this installation and never sends it to Capsules.</p>
  <div className="connection-form-actions">
   <button type="submit" className="primary-button" disabled={save.isPending||!key}>{editing?"Replace Cursor API key":"Save Cursor API key"}</button>
   {editing ? <button type="button" className="secondary" onClick={reset}>Cancel</button> : <button type="button" className="secondary" onClick={()=>dispatchForm({type:"setFallback",value:false,clearKey:true})}>Back to browser sign-in</button>}
  </div>
 </div>}
 </div>)}
 {antigravity && (signedIn ? anotherAccount : connections.data?.antigravityAvailable ? <AntigravitySignInPanel key={attempts.google} onDone={done=>completeSignIn("google",done)}/> : <p>Sign in with Google is unavailable on this installation.</p>)}
 {claude && <div className="claude-login">
 {!fallback && <>
 <p>Sign in with your Claude account.</p>
 <button type="button" className="primary-button claude-sign-in" disabled={busy} onClick={()=>void signIn()}><img src={claudeMark} alt="" />Sign in with Claude</button>
 {continueURL && <p><a href={continueURL} target="_blank" rel="noopener noreferrer">Continue to Claude</a></p>}
 {active&&(active.manual||wantCode) && <><p>{active.manual?"This browser cannot return here automatically. Paste the code Claude shows. Meridian exchanges it and does not keep the code.":"Paste the code Claude shows if the window did not return. Meridian exchanges it and does not keep the code."}</p><label>Authorization code<input type="password" autoComplete="off" value={code} maxLength={2048} disabled={finishing} onChange={event=>dispatchClaude({type:"setCode",value:event.target.value})} onKeyDown={event=>{if(event.key==="Enter"){event.preventDefault();if(!busy&&code.trim())void finish();}}}/></label><button type="button" disabled={busy||!code.trim()} onClick={()=>void finish()}>Finish sign-in</button></>}
 {active&&!active.manual&&!wantCode && <button type="button" className="secondary" onClick={()=>dispatchClaude({type:"setWantCode",value:true})}>Enter the code from Claude</button>}
 {message && <p role="status">{message}</p>}
 <button type="button" className="secondary" onClick={()=>changeForm({type:"setFallback",value:true})}>Use an API key or a setup token instead</button>
 </>}
 {fallback && <div className="claude-login-fallback">
  <div className="choice-row">
   <label><input type="radio" name="claude-login-kind" checked={loginKind==="api_key"} onChange={()=>dispatchForm({type:"setLoginKind",value:"api_key"})}/>API key</label>
   <label><input type="radio" name="claude-login-kind" checked={loginKind==="oauth"} onChange={()=>dispatchForm({type:"setLoginKind",value:"oauth"})}/>Setup token</label>
  </div>
  <input type="password" aria-label={loginKind==="api_key"?"API key":"Setup token"} autoComplete="off" value={key} maxLength={4096} onChange={event=>dispatchForm({type:"setKey",value:event.target.value})}/>
  <button type="submit" disabled={save.isPending||!key}>{editing?`Replace ${savedKind}`:`Save ${savedKind}`}</button>
  {!editing && <button type="button" className="secondary" onClick={reset}>Back to browser sign-in</button>}
 </div>}
</div>}
 {editing && custom && <p>Saving replaces the stored key. Enter it again, or leave it empty if the server needs none.</p>}
 {!claude && !cursor && !signInOnly(activeProvider) && <label>{custom?"API key (optional)":"API key"}<input type="password" autoComplete="off" value={key} required={!custom} maxLength={4096} onChange={event=>dispatchForm({type:"setKey",value:event.target.value})}/></label>}
 {((!claude && !cursor && !signInOnly(activeProvider)) || (editing && !cursor)) && <div className="connection-form-actions">
  {!claude && !cursor && !signInOnly(activeProvider) && <button type="submit" disabled={save.isPending || (!custom && !key) || (custom && !baseUrl) || (activeProvider==="openai-compatible" && !model)}>{editing?(custom?"Save endpoint":"Replace API key"):"Save connection"}</button>}
  {editing && <button type="button" className="secondary" onClick={reset}>Cancel</button>}
 </div>}
 </form>}
 {save.isError && <p role="alert">{normalizeAPIError(save.error).message}</p>}
 </section>;
}
