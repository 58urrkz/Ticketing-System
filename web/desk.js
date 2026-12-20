const main = document.querySelector('main');
const identity = document.querySelector('#identity');
const sessionKey = 'seatnote.session.v1';
const states = {AVAILABLE:'可选',HELD:'已锁座',BOOKED:'已售',PAYMENT_PENDING:'待确认',CONFIRMED:'已确认',CANCELLED:'已取消',EXPIRED:'已到期',USED:'已核销',VALID:'可入场',SUCCEEDED:'成功',FAILED:'失败',ADMITTED:'核销成功',ALREADY_USED:'已核销',INVALID:'无效票'};
const labels = {CONCERT:'音乐',THEATRE:'演出',COMEDY:'喜剧',SPORTS:'体育',OTHER:'其他'};
const stateName = state => states[state] || state || '未知';
const formatDate = value => value ? new Date(value).toLocaleString('zh-CN', {dateStyle:'medium', timeStyle:'short'}) : '';
const currency = new Intl.NumberFormat('zh-CN', {style:'currency', currency:'INR'});
const money = cents => currency.format((cents || 0) / 100);
const pause = (ms, signal) => new Promise(resolve => {
  if (signal.aborted) return resolve();
  const end = () => {clearTimeout(timer);signal.removeEventListener('abort',end);resolve();};
  const timer = setTimeout(end,ms);
  signal.addEventListener('abort',end,{once:true});
});
let session;
try { session = JSON.parse(sessionStorage.getItem(sessionKey) || 'null'); } catch { session = null; }
let active;

function h(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [key,value] of Object.entries(attrs)) {
    if (key.startsWith('on') && typeof value === 'function') node.addEventListener(key.slice(2),value);
    else if (value != null) node.setAttribute(key,value);
  }
  node.append(...children.flat().filter(value=>value != null).map(value => value instanceof Node ? value : document.createTextNode(String(value))));
  return node;
}
const heading = (label,title) => h('div',{class:'heading'},h('h1',{},title),h('span',{class:'tag'},label));
const link = (label,href,cls) => h('a',{href,class:cls},label);
const box = (...children) => h('section',{class:'panel stack'},...children);
const actions = (...children) => h('div',{class:'actions'},...children);
const status = () => h('p',{class:'status muted',role:'status','aria-live':'polite'});
function notify(node,text,isError=false) {node.textContent=text;node.classList.toggle('error',isError);}
function setSession(value) {
  session = value;
  if (value) sessionStorage.setItem(sessionKey,JSON.stringify(value));
  else sessionStorage.removeItem(sessionKey);
  identity.textContent=value?.user?.name || '登录';
}
class APIError extends Error {
  constructor(statusCode, detail) {super(detail);this.status=statusCode;}
}
async function api(path,{method='GET',body,headers={},signal,binary=false}={}) {
  const request = new Headers(headers);
  if (session?.token) request.set('Authorization','Bearer '+session.token);
  if (body && !(body instanceof FormData)) {
    request.set('Content-Type','application/json');
    body=JSON.stringify(body);
  }
  const response=await fetch('/api'+path,{method,body,headers:request,signal});
  if (!response.ok) {
    const problem=await response.json().catch(()=>({}));
    if (response.status===401 && !path.startsWith('/auth/')) setSession(null);
    throw new APIError(response.status,problem.detail || '请求未完成（'+response.status+'）');
  }
  return binary ? response.blob() : response.json();
}
function idempotency() { return crypto.randomUUID?.() || Array.from(crypto.getRandomValues(new Uint8Array(16)),x=>x.toString(16).padStart(2,'0')).join(''); }
function action(text, fn, output, kind) {
  const button=h('button',{type:'button',class:kind},text);
  button.onclick=async()=>{
    button.disabled=true;
    try{await fn(button);}catch(err){if(err.name!=='AbortError')notify(output,err.message,true);}
    finally{button.disabled=button.dataset.blocked==='true';}
  };
  return button;
}
function field(label,name,type='text',extra={}) {
  return h('label',{},label,h('input',{name,type,required:'',...extra}));
}
function submitForm(form, output, fn) {
  form.addEventListener('submit',async e=>{
    e.preventDefault();
    const button=form.querySelector('button[type=submit]');
    button.disabled=true;
    try {await fn(Object.fromEntries(new FormData(form)));}catch(err){if(err.name!=='AbortError')notify(output,err.message,true);}
    finally{button.disabled=false;}
  });
}
const formButton=text=>h('button',{type:'submit'},text);
const route = target => {
  if (location.pathname==='/checkout.html') location.assign('/#'+target);
  else if (location.hash==='#'+target) render();
  else location.hash=target;
};
const loginLink = target => link('登录或注册','#account?next='+encodeURIComponent(target),'button');
const checkoutHref = id => '/checkout.html?booking='+id;
function signinRequired(target){return box(h('h2',{},'请先登录'),h('p',{},'登录后可查看该账号的订单或继续选座。'),loginLink(target));}
async function events(signal) {
  const data=await api('/events',{signal});
  main.replaceChildren(h('section',{class:'hero'},h('div',{class:'eyebrow'},'SEATNOTE / 选座台'),h('h1',{},'下一场，从一个好座位开始。'),h('p',{},'浏览场次，锁定席位，再用模拟结账体验电子票。这里的活动与场馆都是演示数据。')),
    h('section',{class:'stack'},h('h2',{},'开放场次'),data.length?h('div',{class:'grid'},data.map(item=>h('article',{class:'event'},
    h('div',{class:'eyebrow'},labels[item.category]||'活动'),h('h3',{},item.name),h('p',{},item.venue),h('p',{class:'muted'},formatDate(item.startsAt)),h('p',{},item.availableSeats+' 个座位可选 · '+money(item.minPriceCents)+' 起'),
    link('查看场次','#event/'+item.id,item.availableSeats?'button':'button plain')))):box(h('p',{},'暂无场次。'))));
}
function account(query,signal) {
  const proposed=query.get('next') || 'events';
  const next=/^(events|orders|staff|event\/\d+|checkout\/\d+)$/.test(proposed)?proposed:'events';
  const out=status();
  if(session?.token) {
    main.replaceChildren(heading('账号','你好，'+session.user.name),box(h('p',{},session.user.email||'访客'),actions(link('继续','#'+next,'button'),action('退出登录',async()=>{setSession(null);render();},out,'plain')),out));
    return;
  }
  const register=query.get('mode')==='register';
  const form=h('form',{class:'form'},register?field('显示名称','name','text',{maxlength:100}):null,field('邮箱','email','email',{autocomplete:'email'}),field('密码','password','password',{minlength:register?8:undefined,autocomplete:register?'new-password':'current-password'}),out,formButton(register?'创建账号':'登录'));
  submitForm(form,out,async body=>{const result=await api('/auth/'+(register?'register':'login'),{method:'POST',body,signal});setSession(result);route(next);});
  main.replaceChildren(heading('账号',register?'创建买家账号':'登录票序'),box(form,actions(link(register?'已有账号':'注册新账号','#account?'+new URLSearchParams({next,mode:register?'login':'register'})),action('以访客身份进入',async()=>{
    const result=await api('/auth/guest',{method:'POST',signal});setSession(result);route(next);
  },out,'plain'))));
}
async function seatsView(id,signal) {
  const [event,seats]=await Promise.all([api('/events/'+id,{signal}),api('/events/'+id+'/seats',{signal})]);
  const out=status(), selected=new Map(), seatNodes=new Map(), groups=new Map();
  const summary=h('strong',{},'还未选择座位');
  let pendingKey=null;
  const reserve=action('锁定并结账',async button=>{
    if (!selected.size) return;
    if(!session) {route('account?next=event/'+id);return;}
    const ids=[...selected.keys()].sort((a,b)=>a-b);
    const key=ids.join(',');
    if(pendingKey?.value!==key) pendingKey={value:key,id:idempotency()};
    const headers={'Idempotency-Key':pendingKey.id};
    if(event.queueEnabled) {
      notify(out,'正在进入等候区…');
      let queue=await api('/events/'+id+'/queue',{method:'POST',signal});
      while (queue.state==='WAITING' && !signal.aborted) {
        notify(out,'等候位置：'+queue.position);
        await pause(1100,signal); if(signal.aborted)return;
        queue=await api('/events/'+id+'/queue',{signal});
      }
      if(!queue.admissionToken)throw new Error('尚未进入选座窗口，请重试。');
      headers['X-Queue-Token']=queue.admissionToken;
    }
    const order=await api('/bookings',{method:'POST',headers,body:{eventId:id,seatIds:ids},signal});
    button.disabled=true;location.assign(checkoutHref(order.id));
  },out);
  function selection() {
    summary.textContent=selected.size ? selected.size+' 个座位 · '+money([...selected.values()].reduce((v,s)=>v+s.priceCents,0)) : '还未选择座位';
    reserve.dataset.blocked=String(!selected.size);
    reserve.disabled=!selected.size;
  }
  selection();
  seats.forEach(seat=>{
    if(!groups.has(seat.section))groups.set(seat.section,[]);
    groups.get(seat.section).push(seat);
  });
  const sections=[...groups].map(([name,values])=>h('section',{},h('h2',{class:'section-title'},name),h('div',{class:'seatmap'},values.map(seat=>{
    const label=seat.rowLabel+seat.seatNumber;
    const node=h('button',{class:'seat',type:'button','aria-label':name+' '+label+' '+money(seat.priceCents)+' '+stateName(seat.status),'aria-pressed':'false',disabled:seat.status==='AVAILABLE'?null:''},label);
    seatNodes.set(seat.id,{seat,node,label});
    node.onclick=()=>{
      if(selected.has(seat.id)) selected.delete(seat.id);
      else if(selected.size<10) selected.set(seat.id,seat);
      else {notify(out,'每笔订单最多选择 10 个座位。');return;}
      node.setAttribute('aria-pressed',String(selected.has(seat.id)));selection();
    };
    return node;
  }))));
  main.replaceChildren(heading('选座',event.name),h('p',{},event.venue+' · '+formatDate(event.startsAt)),box(h('p',{class:'muted'},'浅绿色为可选座位。座位状态会随其他买家的预订更新。'),sections.length?sections:h('p',{},'暂无座位。')),h('div',{class:'checkoutbar'},actions(summary,reserve),out));
  const stream=new EventSource('/api/events/'+id+'/seats/stream');
  signal.addEventListener('abort',()=>stream.close(),{once:true});
  const update=e=>{
    let changes; try{changes=JSON.parse(e.data);}catch{return;}
    if(!Array.isArray(changes))return;
    for(const change of changes) {
      const row=seatNodes.get(change.id);if(!row)continue;
      row.node.disabled=change.status!=='AVAILABLE';
      row.node.setAttribute('aria-label',row.seat.section+' '+row.label+' '+money(row.seat.priceCents)+' '+stateName(change.status));
      if(row.node.disabled && selected.delete(change.id)){
        row.node.setAttribute('aria-pressed','false');selection();notify(out,'有座位已被锁定，请重新选择。');
      }
    }
  };
  stream.onmessage=update;stream.addEventListener('seats',update);stream.addEventListener('seat-update',update);
}
function stripeURL(raw) {
  try {const url=new URL(raw);return url.origin==='https://checkout.stripe.com' ? url.href : '';}catch{return '';}
}
function paymentText(payment) {
  if(!payment) return '';
  return payment.status==='PENDING'?'正在等待付款结果。': payment.status==='FAILED'?'付款未完成：'+(payment.failureReason || '请查看订单状态。'):stateName(payment.status);
}
async function checkout(id,signal,query) {
  if(!session) {
    main.replaceChildren(heading('结账','订单 #'+id),box(h('h2',{},'请先登录'),link('登录或注册','/#account?next=checkout%2F'+id,'button')));
    return;
  }
  const out=status(), body=h('div',{class:'stack'}), formActions=actions();
  const [initial,options]=await Promise.all([api('/bookings/'+id,{signal}),api('/payment-options',{signal})]);
  const stripeReturn=query.get('stripe');
  const keyByMethod=new Map();
  let current=initial, payment=null, waiting=false;
  async function reload(){
    current=await api('/bookings/'+id,{signal});
    payment=await api('/bookings/'+id+'/payment',{signal}).catch(err=>{if(err.status===404)return null;throw err;});
  }
  async function follow() {
    if(waiting)return;
    waiting=true;
    try {
      for(let i=0;i<90&&!signal.aborted;i++){
        await pause(1500,signal);if(signal.aborted)return;
        await reload();draw();
        if(current.status!=='PAYMENT_PENDING')return;
        if(!stripeReturn && payment?.checkoutUrl) return;
      }
      if(!signal.aborted)notify(out,'暂未收到最终状态。可以返回订单稍后查看。');
    } catch(err) {if(err.name!=='AbortError')notify(out,err.message,true);}
    finally {waiting=false;}
  }
  async function pay(method) {
    if(!keyByMethod.has(method))keyByMethod.set(method,idempotency());
    formActions.querySelectorAll('button').forEach(button=>button.disabled=true);
    try {
      payment=await api('/bookings/'+id+'/payments',{method:'POST',headers:{'Idempotency-Key':keyByMethod.get(method)},body:{paymentToken:method},signal});
      await reload();draw();
      if(method==='stripe_checkout') {
        // Start the hosted sandbox only after an explicit click on its verified link.
        notify(out,'Stripe 沙箱会话准备后，可点「前往 Stripe 沙箱」继续。');
      }
      if(current.status==='PAYMENT_PENDING')void follow();
    } finally {
      formActions.querySelectorAll('button').forEach(button=>button.disabled=false);
    }
  }
  function draw() {
    const href=stripeURL(payment?.checkoutUrl);
    const summary=box(h('h2',{},stateName(current.status)),h('p',{},'金额 '+money(current.totalCents)),
      current.seats?.length?h('p',{class:'muted'},current.seats.map(s=>[s.section,s.rowLabel+s.seatNumber].join(' ')).join('、')):null,
      current.status==='HELD'?h('p',{class:'muted'},'锁座有效至 '+formatDate(current.expiresAt)):null,
      paymentText(payment)?h('p',{},paymentText(payment)):null);
    formActions.replaceChildren();
    if(current.status==='HELD') {
      if(payment?.status==='FAILED')keyByMethod.clear();
      formActions.append(action('模拟支付 '+money(current.totalCents),()=>pay('tok_visa'),out));
      formActions.append(action('模拟付款失败',()=>pay('tok_fail_demo'),out,'plain'));
      if(options.stripe)formActions.append(action('创建 Stripe 沙箱会话',()=>pay('stripe_checkout'),out,'plain'));
      formActions.append(action('取消锁座',async()=>{await api('/bookings/'+id,{method:'DELETE',signal});await reload();draw();},out,'plain'));
    }
    if(href && current.status==='PAYMENT_PENDING' && stripeReturn!=='success')formActions.append(link('前往 Stripe 沙箱',href,'button'));
    formActions.append(link('查看我的订单','/#orders',current.status==='CONFIRMED'?'button':undefined));
    body.replaceChildren(summary,formActions,out);
  }
  if(stripeReturn==='success')notify(out,'已从 Stripe 返回，正在等待服务端确认。');
  if(stripeReturn==='cancel')notify(out,'已从 Stripe 返回。若会话仍有效，可以继续。');
  await reload();main.replaceChildren(heading('结账','订单 #'+id),body);draw();
  if(current.status==='PAYMENT_PENDING')void follow();
}
async function orders(signal) {
  main.replaceChildren(heading('订单与票夹','我的订单'));
  if(!session?.token){main.append(signinRequired('orders'));return;}
  const [bookings,tickets]=await Promise.all([api('/bookings',{signal}),api('/tickets',{signal})]);
  const out=status();
  main.append(h('section',{class:'stack'},h('h2',{},'订单'),bookings.length?h('div',{class:'grid'},bookings.map(item=>box(h('h3',{},'订单 #'+item.id),h('p',{},stateName(item.status)+' · '+money(item.totalCents)),link('查看订单',checkoutHref(item.id))))):box(h('p',{},'还没有订单。'),link('浏览场次','#events','button'))),h('section',{class:'stack'},h('h2',{},'电子票'),out,tickets.length?h('div',{class:'grid'},tickets.map(ticket=>{
    const picture=h('img',{alt:'电子票二维码',width:132,height:132,hidden:''});
    const download=link('保存二维码','');download.hidden=true;
    api('/tickets/'+ticket.id+'/qr.png',{binary:true,signal}).then(blob=>{
      if(signal.aborted)return;
      const url=URL.createObjectURL(blob);
      signal.addEventListener('abort',()=>URL.revokeObjectURL(url),{once:true});
      picture.src=url;picture.hidden=false;download.href=url;download.download='seatnote-ticket-'+ticket.id+'.png';download.hidden=false;
    }).catch(err=>{if(err.name!=='AbortError')notify(out,'二维码暂不可用，请刷新后重试。',true);});
    return h('article',{class:'ticket'+(ticket.status==='USED'?' used':'')},h('span',{class:'tag'},stateName(ticket.status)),h('h3',{},ticket.eventName),h('p',{},ticket.venue+' · '+ticket.seat),h('p',{class:'muted'},formatDate(ticket.startsAt)),h('p',{},h('code',{},ticket.code)),picture,download);
  })):h('p',{class:'muted'},'完成付款后，电子票会出现在这里。')));
}
async function staff(signal) {
  main.replaceChildren(heading('主办方','工作台'));
  if(!session?.token){main.append(signinRequired('staff'));return;}
  const user=await api('/auth/me',{signal});
  if(!user.roles?.includes('ADMIN')){main.append(box(h('p',{},'当前账号没有主办方权限。'),link('切换账号','#account')));return;}
  const out=status(), scanOut=status(), created=status();
  const manual=h('form',{class:'form'},field('票码','code','text',{maxlength:180}),formButton('核销票码'));
  submitForm(manual,out,async body=>{
    const result=await api('/tickets/check-in',{method:'POST',body,signal});notify(out,stateName(result.result),result.result!=='ADMITTED');
  });
  const upload=h('form',{class:'form'},field('二维码图片','image','file',{accept:'image/png,image/jpeg'}),formButton('核销图片'));
  upload.onsubmit=async e=>{
    e.preventDefault();
    const button=upload.querySelector('button');button.disabled=true;
    try{const result=await api('/tickets/check-in/scan',{method:'POST',body:new FormData(upload),signal});notify(scanOut,stateName(result.result),result.result!=='ADMITTED');}
    catch(err){if(err.name!=='AbortError')notify(scanOut,err.message,true);}finally{button.disabled=false;}
  };
  const create=h('form',{class:'form'},field('场次名称','name','text',{maxlength:100}),field('地点','venue','text',{maxlength:100}),field('开始时间','startsAt','datetime-local'),field('分区名','section','text',{maxlength:40}),field('行数','rows','number',{min:1,max:20,value:3}),field('每行座数','perRow','number',{min:1,max:30,value:8}),field('每座价格（INR 最小单位）','price','number',{min:0,value:15000}),h('label',{},h('input',{name:'queue',type:'checkbox',style:'width:auto;display:inline'}),' 启用等候区'),formButton('创建场次'));
  submitForm(create,created,async data=>{
    const result=await api('/events',{method:'POST',signal,body:{name:data.name,venue:data.venue,startsAt:new Date(data.startsAt).toISOString(),category:'OTHER',queueEnabled:!!data.queue,sections:[{name:data.section,rows:Number(data.rows),seatsPerRow:Number(data.perRow),priceCents:Number(data.price)}]}});
    created.replaceChildren('已创建。 ',link('打开场次','#event/'+result.id));create.reset();
  });
  main.append(h('div',{class:'grid'},box(h('h2',{},'验票'),manual,out,upload,scanOut),box(h('h2',{},'发布演示场次'),create,created)));
}
async function render() {
  active?.abort();
  active=new AbortController();
  const signal=active.signal;
  const [raw,q]=location.hash.slice(1).split('?');
  const query=new URLSearchParams(location.pathname==='/checkout.html'?location.search:q);
  const [view,id]=location.pathname==='/checkout.html'?['checkout',query.get('booking')]:(raw || 'events').split('/');
  setSession(session);
  main.replaceChildren(h('p',{role:'status'},'正在加载…'));
  try{
    if(view==='account')account(query,signal);
    else if(view==='events')await events(signal);
    else if(view==='event' && /^\d+$/.test(id))await seatsView(Number(id),signal);
    else if(view==='checkout' && /^\d+$/.test(id))await checkout(Number(id),signal,query);
    else if(view==='orders')await orders(signal);
    else if(view==='staff')await staff(signal);
    else if(view==='content'){location.replace('/#events');}
    else main.replaceChildren(box(h('h1',{},'找不到这个页面'),link('回到场次','#events')));
  }catch(err){
    if(signal.aborted || err.name==='AbortError')return;
    main.replaceChildren(box(h('h1',{},'暂时无法打开'),h('p',{class:'error'},err.message),link('回到场次','/#events')));
  }
}
document.querySelector('.skip').addEventListener('click',e=>{e.preventDefault();main.focus();});
window.addEventListener('hashchange',render);
render();
